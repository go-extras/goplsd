package editor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

func (s *session) prepareInitialize(message *envelope) error {
	var params map[string]json.RawMessage
	if json.Unmarshal(message.Params, &params) != nil {
		return s.protocolFailure(nil)
	}
	var root string
	if raw := params["rootUri"]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &root); err != nil {
			return err
		}
		path, err := watch.URIPath(root)
		if err != nil {
			return err
		}
		root = path
	} else {
		if raw := params["rootPath"]; len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &root); err != nil {
				return err
			}
		}
	}
	var folders []struct {
		URI string `json:"uri"`
	}
	if raw := params["workspaceFolders"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &folders); err != nil {
			return err
		}
	}
	if len(folders) > 1 {
		return s.failure(contract.CodeAmbiguousContext, nil)
	}
	if len(folders) == 1 {
		path, err := watch.URIPath(folders[0].URI)
		if err != nil {
			return err
		}
		if root != "" && !sameRoot(root, path) {
			return s.failure(contract.CodeConflict, nil)
		}
		root = path
	}
	if root == "" || !sameRoot(root, s.spec.Root) {
		return s.failure(contract.CodeConflict, errors.New("editor root must match selected context"))
	}
	s.editorRoot = root
	if runtime.GOOS == "windows" && len(params["rootPath"]) > 0 && string(params["rootPath"]) != "null" {
		canonical, err := json.Marshal(s.spec.Root)
		if err != nil {
			return err
		}
		params["rootPath"] = canonical
	}
	var client struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(params["clientInfo"], &client) == nil && client.Name != "" {
		if len(client.Name) > 256 {
			return s.failure(contract.CodeResourceExhausted, nil)
		}
		s.mu.Lock()
		s.info.Client = client.Name
		s.mu.Unlock()
	}
	var settings map[string]any
	if raw := params["initializationOptions"]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
	}
	merged, err := s.settings(settings)
	if err != nil {
		return err
	}
	s.clientSettings = settings
	params["initializationOptions"], err = json.Marshal(merged)
	if err != nil {
		return err
	}
	message.Params, err = json.Marshal(params)
	return err
}
func sameRoot(a, b string) bool {
	left, err := safefs.OpenRoot(a)
	if err != nil {
		return false
	}
	leftInfo, leftErr := left.Stat(".")
	leftClose := left.Close()
	right, err := safefs.OpenRoot(b)
	if err != nil {
		return false
	}
	rightInfo, rightErr := right.Stat(".")
	rightClose := right.Close()
	return leftErr == nil && leftClose == nil && rightErr == nil && rightClose == nil && os.SameFile(leftInfo, rightInfo)
}
func (s *session) settings(input map[string]any) (map[string]any, error) {
	result := make(map[string]any, len(input)+len(s.spec.Configuration)+2)
	maps.Copy(result, input)
	for key, value := range s.spec.Configuration {
		if key == "directoryFilters" || key == "env" {
			continue
		}
		if supplied, ok := input[key]; ok {
			left, err := json.Marshal(supplied)
			if err != nil {
				return nil, err
			}
			right, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(left, right) {
				return nil, s.failure(contract.CodeConflict, errors.New("editor configuration conflicts with the selected profile: "+key))
			}
		}
		result[key] = value
	}
	if result["linksInHover"] == "gopls" || result["allowImplicitNetworkAccess"] == true || result["vulncheck"] != nil && result["vulncheck"] != "Off" {
		return nil, s.failure(contract.CodePermissionDenied, errors.New("editor setting enables unmanaged network or subprocess effects"))
	}
	environment := make(map[string]string, len(s.spec.Environment))
	for _, item := range s.spec.Environment {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			environment[key] = value
		}
	}
	if supplied, ok := input["env"]; ok {
		encoded, err := json.Marshal(supplied)
		if err != nil {
			return nil, err
		}
		var values map[string]string
		if err = json.Unmarshal(encoded, &values); err != nil {
			return nil, err
		}
		for key, value := range values {
			if wanted, exists := environment[key]; !exists || wanted != value {
				return nil, s.failure(contract.CodeConflict, errors.New("editor environment requires a matching named profile"))
			}
		}
	}
	s.applyBuildEnvironment(environment)
	result["env"] = environment
	result["fileWatcher"] = "off"
	result["telemetryPrompt"] = false
	// Native's Prompt default can initiate vulnerability queries. This managed
	// session has no authorized independent network workflow.
	result["vulncheck"] = "Off"
	filters := append([]string(nil), s.spec.Filters...)
	if supplied, ok := input["directoryFilters"]; ok {
		encoded, err := json.Marshal(supplied)
		if err != nil {
			return nil, err
		}
		var values []string
		if err = json.Unmarshal(encoded, &values); err != nil {
			return nil, err
		}
		for _, value := range values {
			if !slices.Contains(filters, value) {
				filters = append(filters, value)
			}
		}
	}
	// Profile exclusions are already a mandatory final suffix. Re-append them
	// after editor filters, which may otherwise opt nested worktrees back in.
	filters = append(filters, s.spec.Filters...)
	if len(filters) > 0 || s.spec.Filters != nil || input["directoryFilters"] != nil {
		result["directoryFilters"] = append([]string{}, filters...)
	} else {
		// An omitted setting preserves the upstream default. JSON null is
		// invalid for gopls's directoryFilters and poisons load diagnostics.
		delete(result, "directoryFilters")
	}
	return result, nil
}
func (s *session) prepareConfiguration(message *envelope) error {
	var values []map[string]any
	if err := json.Unmarshal(message.Result, &values); err != nil {
		return err
	}
	if len(values) > 256 {
		return s.failure(contract.CodeResourceExhausted, nil)
	}
	for i, value := range values {
		merged, err := s.settings(value)
		if err != nil {
			return err
		}
		values[i] = merged
	}
	result, err := json.Marshal(values)
	message.Result = result
	return err
}
func (s *session) prepareSettingsNotification(message *envelope) error {
	var params map[string]json.RawMessage
	if err := json.Unmarshal(message.Params, &params); err != nil {
		return err
	}
	var settings map[string]any
	if err := json.Unmarshal(params["settings"], &settings); err != nil {
		return err
	}
	if inner, ok := settings["gopls"]; ok {
		raw, err := json.Marshal(inner)
		if err != nil {
			return err
		}
		var values map[string]any
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		merged, err := s.settings(values)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.clientSettings = values
		s.mu.Unlock()
		settings["gopls"] = merged
	} else {
		merged, err := s.settings(settings)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.clientSettings = settings
		s.mu.Unlock()
		settings = merged
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	params["settings"] = raw
	message.Params, err = json.Marshal(params)
	return err
}
func cloneDocuments(source map[string]editguard.Document) map[string]editguard.Document {
	result := make(map[string]editguard.Document, len(source))
	maps.Copy(result, source)
	return result
}
func (s *session) updatedDocuments(message envelope) (map[string]editguard.Document, error) {
	s.mu.Lock()
	documents := cloneDocuments(s.documents)
	s.mu.Unlock()
	var params struct {
		TextDocument struct {
			URI     string  `json:"uri"`
			Version *int32  `json:"version"`
			Text    *string `json:"text"`
		} `json:"textDocument"`
		Changes []struct {
			Range *struct {
				Start point `json:"start"`
				End   point `json:"end"`
			} `json:"range"`
			Text string `json:"text"`
		} `json:"contentChanges"`
	}
	if err := json.Unmarshal(message.Params, &params); err != nil {
		return nil, err
	}
	s.mu.Lock()
	snapshot := s.inventory
	s.mu.Unlock()
	path, err := editguard.ResolveReadURI(s.policy(snapshot, "editor:"+s.info.Handle), params.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	uri := watch.PathURI(path)
	doc, open := documents[uri]
	// Native overlays are keyed by the exact protocol URI. A physically equal
	// alias must not advance our version while native gopls rejects the mutation
	// as a change to an unopened document.
	if open && doc.URI != params.TextDocument.URI {
		return nil, s.failure(contract.CodeConflict, errors.New("document mutation must use its original didOpen URI"))
	}
	switch message.Method {
	case "textDocument/didOpen":
		if open || params.TextDocument.Version == nil || params.TextDocument.Text == nil {
			return nil, s.failure(contract.CodeConflict, nil)
		}
		doc = editguard.Document{URI: params.TextDocument.URI, Version: *params.TextDocument.Version, Content: []byte(*params.TextDocument.Text)}
		documents[uri] = doc
	case "textDocument/didChange":
		if !open || params.TextDocument.Version == nil || *params.TextDocument.Version <= doc.Version || len(params.Changes) == 0 {
			return nil, s.failure(contract.CodeConflict, nil)
		}
		for _, change := range params.Changes {
			if change.Range == nil {
				doc.Content = []byte(change.Text)
				continue
			}
			start, ok := offset(doc.Content, change.Range.Start)
			if !ok {
				return nil, s.protocolFailure(nil)
			}
			end, ok := offset(doc.Content, change.Range.End)
			if !ok || end < start {
				return nil, s.protocolFailure(nil)
			}
			if len(doc.Content)-end+start+len(change.Text) > s.registry.limits.MaxResultBytes {
				return nil, s.failure(contract.CodeResourceExhausted, nil)
			}
			updated := append([]byte(nil), doc.Content[:start]...)
			updated = append(updated, change.Text...)
			doc.Content = append(updated, doc.Content[end:]...)
		}
		doc.Version = *params.TextDocument.Version
		documents[uri] = doc
	case "textDocument/didClose":
		if !open {
			return nil, s.failure(contract.CodeConflict, nil)
		}
		delete(documents, uri)
	case "textDocument/didSave":
		if !open {
			return nil, s.failure(contract.CodeConflict, nil)
		}
	default:
		return nil, s.failure(contract.CodeUnsupportedBackend, nil)
	}
	if len(documents) > min(s.registry.limits.MaxFiles, 1024) {
		return nil, s.failure(contract.CodeResourceExhausted, nil)
	}
	var total int64
	for _, document := range documents {
		if !utf8.Valid(document.Content) || len(document.Content) > s.registry.limits.MaxResultBytes {
			return nil, s.failure(contract.CodeResourceExhausted, nil)
		}
		total += int64(len(document.Content))
	}
	if total > min(s.registry.limits.MaxInventoryBytes, 32<<20) {
		return nil, s.failure(contract.CodeResourceExhausted, nil)
	}
	return documents, nil
}

type point struct {
	Line      uint32 `json:"line"`
	Character uint32 `json:"character"`
}

func offset(content []byte, p point) (int, bool) {
	start := 0
	for line := uint32(0); line < p.Line; line++ {
		index := bytes.IndexByte(content[start:], '\n')
		if index < 0 {
			return 0, false
		}
		start += index + 1
	}
	units := uint32(0)
	for start < len(content) && content[start] != '\r' && content[start] != '\n' {
		if units == p.Character {
			return start, true
		}
		r, size := utf8.DecodeRune(content[start:])
		if r == utf8.RuneError && size == 1 {
			return 0, false
		}
		units++
		if r > 0xffff {
			units++
		}
		if units > p.Character {
			return 0, false
		}
		start += size
	}
	return start, units == p.Character
}

type refreshObservation struct {
	previous watch.Snapshot
	observed watch.Snapshot
	snapshot watch.Snapshot
	sequence uint64
	unstable bool
	loaded   bool // the upstream had loaded its packages before the scan
}

type refreshTrigger uint8

const (
	requestRefresh refreshTrigger = iota
	changeRefresh
	periodicRefresh
)

func (s *session) observeRefresh(ctx context.Context, trigger refreshTrigger) (refreshObservation, error) {
	if s.editorRoot != s.spec.Root && !sameRoot(s.editorRoot, s.spec.Root) {
		return refreshObservation{}, s.failure(contract.CodeStaleGeneration, nil)
	}
	s.mu.Lock()
	observation := refreshObservation{previous: s.inventory, observed: s.inventory, sequence: s.info.DiskSequence, unstable: s.diskUnstable}
	if s.diskUnstable {
		observation.observed = s.fencedDisk
	}
	upstream := s.upstream
	s.mu.Unlock()
	if loader, ok := upstream.(loadSettler); ok {
		observation.loaded = loader.EndLoads()
	}
	snapshot, err := s.observeInputs(ctx, observation.previous, trigger)
	if err != nil {
		return refreshObservation{}, err
	}
	observation.snapshot = snapshot
	return observation, nil
}

func (s *session) observeInputs(ctx context.Context, previous watch.Snapshot, trigger refreshTrigger) (watch.Snapshot, error) {
	s.mu.Lock()
	s.info.DiskProofs++
	s.mu.Unlock()
	if s.refreshInputs != nil {
		if trigger == periodicRefresh {
			return s.refreshInputs.ObservePoll(ctx)
		}
		return s.refreshInputs.Observe(ctx)
	}
	// Unit fixtures that bypass session startup retain the same fail-closed
	// observation without constructing a long-lived coordinator.
	return watch.ScanReuse(ctx, s.watchOptions, previous)
}

// inputsAfterFence looks at the inputs once more after native has taken up the
// snapshot.
func (s *session) inputsAfterFence(ctx context.Context, snapshot watch.Snapshot) (watch.Snapshot, error) {
	if s.refreshInputs != nil {
		return s.refreshInputs.ObserveUndisturbed(ctx)
	}
	return watch.ScanReuse(ctx, s.watchOptions, snapshot)
}

func (s *session) recordInputScan(snapshot watch.Snapshot) {
	s.mu.Lock()
	s.info.DiskScans++
	s.info.DiskHashedBytes += snapshot.HashedBytes
	s.info.DiskReusedBytes += snapshot.ReusedBytes
	s.mu.Unlock()
}

func (s *session) refresh(ctx context.Context) error {
	observation, err := s.observeRefresh(ctx, requestRefresh)
	if err != nil {
		return err
	}
	return s.commitRefresh(ctx, observation)
}

func (s *session) commitRefresh(ctx context.Context, observation refreshObservation) error {
	return s.commitRefreshTraced(ctx, observation, nil)
}

// A loadSettler loads its packages in the background.
type loadSettler interface {
	manager.LoadSettler
	EndLoads() bool
}

// settleLoad tells the upstream whether the files are still those from before
// its load. Only an observation that began after the load can show that nothing
// has changed. A change ends the use of the load at once.
func (s *session) settleLoad(ctx context.Context, before, after watch.Snapshot, loaded bool) {
	s.mu.Lock()
	settler, ok := s.upstream.(loadSettler)
	if !ok || s.loadSettled || !loaded && watch.Untouched(before, after) {
		s.mu.Unlock()
		return
	}
	s.loadSettled = true
	s.mu.Unlock()
	settler.SettleLoad(ctx, before, after)
}

func (s *session) commitRefreshTraced(ctx context.Context, observation refreshObservation, trace *refreshTrace) error {
	previous := observation.previous
	observed := observation.observed
	snapshot := observation.snapshot
	if trace != nil {
		trace.stage = refreshStageCommit
	}
	s.mu.Lock()
	currentObserved := s.inventory
	if s.diskUnstable {
		currentObserved = s.fencedDisk
	}
	if s.info.DiskSequence != observation.sequence || s.inventory.Revision != previous.Revision ||
		s.diskUnstable != observation.unstable || currentObserved.Revision != observed.Revision {
		s.mu.Unlock()
		return s.failure(contract.CodeNotReady, nil)
	}
	s.mu.Unlock()
	for _, path := range s.spec.DeclarationFiles {
		before, b := previous.Entries[path]
		after, a := snapshot.Entries[path]
		if a != b || a && !before.SameContent(after) {
			return s.failure(contract.CodeStaleGeneration, nil)
		}
	}
	s.settleLoad(ctx, previous, snapshot, observation.loaded)
	// An unchanged stable observation has nothing to synchronize with native.
	// Avoid holding the semantic lane for a protocol fence and a second scan.
	if !observation.unstable && observed.Revision == snapshot.Revision {
		// An idle poll retries a pending rebuild. External inputs are
		// otherwise checked when a semantic request uses the cache.
		if _, ready := s.buildRevision(); trace != nil && ready {
			return nil
		}
		return s.refreshBuildInputs(ctx, previous, snapshot)
	}
	if observed.Revision != snapshot.Revision {
		s.mu.Lock()
		s.invalidateDiskLocked(observed)
		s.mu.Unlock()
		events := s.diskEvents(observed, snapshot)
		if trace != nil {
			trace.events = len(events)
		}
		finished := trace.begin(refreshStageNotify)
		for len(events) > 0 {
			n := min(len(events), 1024)
			if err := s.notify(ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": events[:n]}); err != nil {
				finished()
				return err
			}
			events = events[n:]
		}
		finished()
		// Notifications are ordered on the native connection. Once every batch
		// has been written, snapshot is the state native will incorporate even
		// if the following fence times out. Preserve that baseline so a later
		// reversion is sent instead of being mistaken for no change.
		s.mu.Lock()
		s.fencedDisk = snapshot
		s.mu.Unlock()
	}
	if err := s.refreshBuildInputs(ctx, observed, snapshot); err != nil {
		return err
	}
	// gopls v0.24.0's AsyncHandler serializes didModifyFiles before the next
	// request. This fence confirms that the session incorporated preceding disk
	// and overlay notifications; it does not wait for background diagnostics.
	finished := trace.begin(refreshStageFence)
	if err := s.fence(ctx); err != nil {
		finished()
		return err
	}
	finished()
	finished = trace.begin(refreshStageVerify)
	after, err := s.inputsAfterFence(ctx, snapshot)
	finished()
	if err != nil {
		return err
	}
	if after.Revision != snapshot.Revision {
		s.mu.Lock()
		s.invalidateDiskLocked(snapshot)
		s.mu.Unlock()
		return s.failure(contract.CodeNotReady, nil)
	}
	s.mu.Lock()
	if previous.Revision != snapshot.Revision || s.diskUnstable {
		s.inventory = snapshot
		s.info.DiskSequence++
		s.diskUnstable = false
		s.fencedDisk = watch.Snapshot{}
		s.replaceDeliveryLocked()
	}
	s.mu.Unlock()
	return nil
}

// Keep the last fenced native observation independently of the last published
// stable inventory. If a file changes and then reverts while scans race, the
// next poll must invalidate native's intermediate state before publishing it.
func (s *session) invalidateDiskLocked(observed watch.Snapshot) {
	if !s.diskUnstable {
		s.diskUnstable = true
		s.replaceDeliveryLocked()
	}
	s.fencedDisk = observed
}

// Inventory roots use canonical spelling. Native gopls may key its snapshots
// by the editor's original root URI, so invalidate both spellings when a
// validated ancestor alias refers to the same workspace.
func (s *session) diskEvents(before, after watch.Snapshot) []watch.Event {
	events := watch.Diff(before, after)
	if runtime.GOOS == "windows" || s.editorRoot == s.spec.Root {
		return events
	}
	for _, event := range events {
		path, err := watch.URIPath(event.URI)
		if err != nil {
			continue
		}
		alias := watch.PathURI(s.editorPath(path))
		if alias != event.URI {
			events = append(events, watch.Event{URI: alias, Type: event.Type})
		}
	}
	return events
}

func (s *session) editorPath(path string) string {
	if s.editorRoot == s.spec.Root || !watch.Within(s.spec.Root, path) {
		return path
	}
	relative, err := filepath.Rel(s.spec.Root, path)
	if err != nil {
		return path
	}
	return filepath.Join(s.editorRoot, relative)
}

func (s *session) policy(snapshot watch.Snapshot, client string) editguard.Policy {
	return editguard.Policy{Identity: s.identity(), ProfileKey: s.spec.ProfileKey, OriginClient: client, DiskRevision: snapshot.Revision, Root: s.spec.Root, ReadRoots: s.spec.ReadRoots, EditRoots: s.spec.EditRoots, ModuleRoots: s.spec.ModuleRoots, ExcludedRoots: s.spec.ExcludedRoots, Snapshot: snapshot, MaxBytes: s.registry.limits.MaxResultBytes, MaxFiles: s.registry.limits.MaxFiles}
}
func (s *session) validateApply(raw json.RawMessage) error {
	var params struct {
		Edit json.RawMessage `json:"edit"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return err
	}
	s.mu.Lock()
	snapshot := s.inventory
	documents := cloneDocuments(s.documents)
	s.mu.Unlock()
	_, err := editguard.ValidateWorkspaceEdit(s.ctx, s.policy(snapshot, "editor:"+s.info.Handle), params.Edit, documents)
	return err
}
func (s *session) metadata(client string) manager.Metadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	versions := make(map[string]int32, len(s.documents))
	for uri, doc := range s.documents {
		if doc.URI != "" {
			uri = doc.URI
		}
		versions[uri] = doc.Version
	}
	return manager.Metadata{Identity: s.info.Identity, Sequence: s.info.DiskSequence, Revision: s.inventory.Revision, Fresh: !s.diskUnstable && (s.buildInputs == nil || !s.buildInputs.pending), ProfileKey: s.spec.ProfileKey, OriginClient: client, EditorSession: s.info.Handle, NativeSession: s.info.NativeSession, DocumentSequence: s.info.DocumentSequence, Documents: versions}
}
func metadataEqual(a, b manager.Metadata) bool {
	return a.Fresh && b.Fresh && a.Identity == b.Identity && a.Sequence == b.Sequence && a.Revision == b.Revision && a.EditorSession == b.EditorSession && a.NativeSession == b.NativeSession && a.DocumentSequence == b.DocumentSequence && reflect.DeepEqual(a.Documents, b.Documents)
}
