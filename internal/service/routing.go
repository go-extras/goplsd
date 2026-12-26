package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

func bytesReader(data []byte) io.Reader { return bytes.NewReader(data) }

func (s *Service) Attach(ctx context.Context, selection bridge.Selection, clientID string) (bridge.Binding, error) {
	return s.attach(ctx, selection, clientID, attachForRequest)
}

// AttachInitialization applies the initialization budget while a new MCP
// connection waits for its first keeper. Tool-time routing uses Attach and the
// ordinary request budget.
func (s *Service) AttachInitialization(ctx context.Context, selection bridge.Selection, clientID string) (bridge.Binding, error) {
	return s.attach(ctx, selection, clientID, attachInitially)
}

// attachPurpose selects the budget of an attachment.
type attachPurpose int

const (
	attachForRequest attachPurpose = iota
	attachInitially
	attachAhead // for no client
)

func (s *Service) attach(ctx context.Context, selection bridge.Selection, clientID string, purpose attachPurpose) (bridge.Binding, error) {
	finish, err := s.admitOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer finish()
	if (selection.Indexed || selection.Hybrid) && (selection.EditorSession != "" || selection.Multi) || selection.Indexed && selection.Hybrid {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	if selection.EditorSession != "" {
		return s.attachEditor(ctx, selection, clientID)
	}
	resolved, unlock, err := s.resolveForAttach(ctx, selection)
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		if selection.Indexed || selection.Hybrid {
			return nil, failure(contract.CodeUnavailableRoot, nil)
		}
		return nil, nil
	}
	defer unlock()
	release, err := s.holdResolution(*resolved)
	if err != nil {
		return nil, err
	}
	defer release()
	spec, specErr := contextSpec(*resolved)
	var hybrid *hybridBinding
	if specErr == nil && selection.Hybrid {
		var goflags string
		for _, setting := range resolved.Profile.Environment {
			if value, ok := strings.CutPrefix(setting, "GOFLAGS="); ok {
				goflags = value
				break
			}
		}
		tags, err := project.EffectiveBuildTags(resolved.Profile.BuildFlags, goflags)
		if err != nil {
			return nil, err
		}
		hybrid = &hybridBinding{service: s, resolved: *resolved, native: spec, nativeTags: tags, clientID: clientID}
		if specErr = hybrid.prepareCatalog(); specErr != nil {
			return nil, specErr
		}
	}
	if specErr == nil && (selection.Indexed || selection.Hybrid) {
		spec, specErr = indexedSpec(*resolved, spec)
		if hybrid != nil && codeIs(specErr, contract.CodeIndexProfile) {
			spec, specErr = hybrid.native, nil
		}
	}
	var beforeClose func([]string)
	if specErr == nil && spec.Indexed {
		var releaseArtifacts func()
		beforeClose = func(ids []string) {
			releaseArtifacts = s.index.pinReplacement(spec.ShardKey, ids)
		}
		defer func() {
			if releaseArtifacts != nil {
				releaseArtifacts()
			}
		}()
	}
	if purpose == attachAhead {
		// Only a client replaces the older contexts.
		if s.hasOlderContext(*resolved) {
			return nil, nil
		}
		err = s.checkResolution(ctx, *resolved)
	} else {
		err = s.retireSuperseded(ctx, *resolved, beforeClose)
	}
	if err != nil {
		return nil, err
	}
	if specErr != nil {
		s.manager.RecordFailure(resolved.ProjectID, specErr)
		return nil, specErr
	}
	// A cold build for a cgo profile can outlast an ordinary
	// tool call. This profile has no indexed route, so initialize its
	// embedded keeper under the connection's startup deadline.
	nativeOnly := hybrid != nil && !spec.Indexed
	warmCgo := purpose == attachInitially && s.embedded && resolved.Profile.CGO == "1" &&
		(runtime.GOOS == "linux" || runtime.GOOS == "darwin")
	if nativeOnly && !warmCgo {
		return hybrid, nil
	}
	var lease *manager.Lease
	switch purpose {
	case attachInitially:
		lease, err = s.manager.AcquireInitialization(ctx, spec, clientID, 0)
	case attachAhead:
		lease, err = s.manager.AcquireAhead(ctx, spec, clientID, loadsAheadLimit(s.config.Limits.MaxInitializations))
	default:
		lease, err = s.manager.Acquire(ctx, spec, clientID, 0)
	}
	if err != nil {
		return nil, err
	}
	binding := &checkedBinding{service: s, resolved: *resolved, lease: lease, indexed: spec.Indexed}
	if err := binding.check(ctx); err != nil {
		// A canceled check says nothing about the keeper's validity.
		// Other clients may still be using it.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.Join(err, lease.Release())
		}
		return nil, errors.Join(err, lease.Release(), s.manager.Remove(ctx, spec.Key))
	}
	if nativeOnly {
		// The catalog holds no lease. Calls borrow their own checked
		// lease, even when the keeper is still warm.
		if err := lease.Release(); err != nil {
			return nil, err
		}
		return hybrid, nil
	}
	if hybrid != nil {
		hybrid.index = binding
		hybrid.indexTags = spec.IndexTags
		return hybrid, nil
	}
	return binding, nil
}

func (s *Service) retireSuperseded(ctx context.Context, resolved workspace.Context, beforeClose func([]string)) error {
	if err := s.checkResolution(ctx, resolved); err != nil {
		return err
	}
	s.mu.Lock()
	ids := s.supersededLocked(resolved)
	s.mu.Unlock()
	if beforeClose != nil {
		beforeClose(ids)
	}
	for _, id := range ids {
		if err := s.closeContext(ctx, id); err != nil {
			return err
		}
		s.mu.Lock()
		delete(s.contexts, id)
		s.mu.Unlock()
	}
	return nil
}

// supersededLocked returns the other contexts of the same project, root and
// profile. They are from an older configuration.
func (s *Service) supersededLocked(resolved workspace.Context) (ids []string) {
	for id, record := range s.contexts {
		old := record.Context
		if id != resolved.ID && old.ProjectID == resolved.ProjectID && old.Root == resolved.Root && old.Profile.Name == resolved.Profile.Name {
			ids = append(ids, id)
		}
	}
	return ids
}

// hasOlderContext reports whether a superseded context can have clients. They
// keep it until they ask again.
func (s *Service) hasOlderContext(resolved workspace.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	superseded := s.supersededLocked(resolved)
	return slices.ContainsFunc(superseded, func(id string) bool { return s.contexts[id].Pins > 0 }) ||
		slices.ContainsFunc(s.manager.Status().Contexts, func(status manager.ContextStatus) bool {
			return canHaveClients(status) && slices.Contains(superseded, status.ContextID)
		})
}

// canHaveClients reports whether somebody can still use a context. A failed one
// keeps its clients, which can recover if the old inputs come back.
func canHaveClients(status manager.ContextStatus) bool {
	return status.State != "failed" || status.Clients > 0
}

func resolutionScope(projectID, root, profile string) string {
	return projectID + "\x00" + root + "\x00" + profile
}

func (s *Service) resolveForAttach(ctx context.Context, selection bridge.Selection) (*workspace.Context, func(), error) {
	target, err := s.selectResolution(ctx, selection)
	if err != nil || target == nil {
		return nil, nil, err
	}
	key := target.scope()
	unlock, err := s.lockScope(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	// Project membership and the default profile may change while this
	// attach waits. Resolve Go only for the target selected under the gate.
	target, err = s.selectResolution(ctx, selection)
	if err != nil || target == nil {
		unlock()
		return nil, nil, err
	}
	if target.scope() != key {
		unlock()
		return nil, nil, failure(contract.CodeStaleGeneration, nil)
	}
	resolved, err := s.resolveTarget(ctx, selection, *target)
	if err != nil || resolved == nil {
		unlock()
		// No context exists yet, so nothing else would show why the
		// project cannot be opened.
		s.manager.RecordFailure(target.project.ID, err)
		return nil, nil, err
	}
	if resolutionScope(resolved.ProjectID, resolved.Root, resolved.Profile.Name) != key {
		unlock()
		return nil, nil, failure(contract.CodeStaleGeneration, nil)
	}
	return resolved, unlock, nil
}

// Only competing attaches to the same project/root/profile serialize. The
// entry exists only while an attach owns or waits for it.
func (s *Service) lockScope(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	if s.scopeGates == nil {
		s.scopeGates = make(map[string]*scopeGate)
	}
	gate := s.scopeGates[key]
	if gate == nil {
		gate = &scopeGate{ready: make(chan struct{}, 1)}
		gate.ready <- struct{}{}
		s.scopeGates[key] = gate
	}
	gate.users++
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		gate.users--
		if gate.users == 0 {
			delete(s.scopeGates, key)
		}
		s.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	case <-gate.ready:
		var once sync.Once
		return func() { once.Do(func() { gate.ready <- struct{}{}; forget() }) }, nil
	}
}

func contextSpec(resolved workspace.Context) (manager.Spec, error) {
	settings := make(map[string]any)
	for key, value := range resolved.Profile.Settings {
		var decoded any
		if err := json.Unmarshal(value, &decoded); err != nil {
			return manager.Spec{}, failure(contract.CodeInvalidConfiguration, err)
		}
		settings[key] = decoded
	}
	if len(resolved.Profile.BuildFlags) > 0 {
		settings["buildFlags"] = slices.Clone(resolved.Profile.BuildFlags)
	}
	var filters []string
	var moduleRoots []string
	var declarationFiles []string
	for _, module := range resolved.Modules {
		moduleRoots = append(moduleRoots, module.Directory)
	}
	for _, path := range resolved.ConfigurationFiles {
		if path == resolved.WorkspaceFile || resolved.WorkspaceFile != "" && path == resolved.Profile.GOWORK || filepath.Base(path) == "go.mod" {
			declarationFiles = append(declarationFiles, path)
		}
	}
	if raw := resolved.Profile.Settings["directoryFilters"]; raw != nil {
		if err := json.Unmarshal(raw, &filters); err != nil {
			return manager.Spec{}, failure(contract.CodeInvalidConfiguration, err)
		}
	}
	// gopls needs a filter for each excluded checkout. The inventory leaves the
	// excluded roots out itself, and it can prove that a tree is unchanged much
	// faster without filters for single paths. A pattern can match more.
	filters = slices.DeleteFunc(filters, func(filter string) bool {
		path, exclusion := strings.CutPrefix(filter, "-")
		return exclusion && !strings.Contains(path, "*") && slices.Contains(resolved.ExcludedRoots, filepath.Join(resolved.Root, filepath.FromSlash(path)))
	})
	return manager.Spec{Key: resolved.ID, ContextID: resolved.ID, ProjectID: resolved.ProjectID,
		RepositoryID: resolved.Checkout.RepositoryID, GitDirectory: resolved.Checkout.GitDirectory,
		Root: resolved.Root, CheckoutRoot: resolved.Checkout.Root, ReadRoots: resolved.SourceRoots, ModuleRoots: moduleRoots, EditRoots: resolved.EditRoots,
		ExcludedRoots: resolved.ExcludedRoots, ConfigurationFiles: resolved.ConfigurationFiles, DeclarationFiles: declarationFiles,
		Filters: filters, WorkspaceDisabled: resolved.WorkspaceMode == "off" && resolved.WorkspaceFile == "", ProfileKey: resolved.Profile.Fingerprint, ShardKey: resolved.Profile.ShardKey,
		Environment: resolved.Profile.Environment, LaunchEnvironment: resolved.Profile.LaunchEnvironment,
		GoExecutable: resolved.Profile.GoPath, GoVersion: resolved.Profile.GoVersion, Configuration: settings}, nil
}

type resolutionTarget struct {
	project         project.Project
	root            string
	profile         string
	contextRevision uint64
	explicit        bool
}

func (t resolutionTarget) scope() string {
	return resolutionScope(t.project.ID, t.root, t.profile)
}

func (s *Service) selectResolution(ctx context.Context, selection bridge.Selection) (*resolutionTarget, error) {
	if selection.ContextID != "" {
		if selection.Root != "" || selection.Profile != "" || len(selection.Roots) > 0 {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		s.mu.Lock()
		record, ok := s.contexts[selection.ContextID]
		s.mu.Unlock()
		if !ok {
			return nil, failure(contract.CodeUnknownContext, nil)
		}
		p, err := s.registry.Get(ctx, record.Context.ProjectID)
		if err != nil {
			return nil, failure(contract.CodeUnknownContext, err)
		}
		if p.Revision != record.Context.ProjectRevision {
			return nil, failure(contract.CodeStaleGeneration, nil)
		}
		return &resolutionTarget{project: p, root: record.Context.Root, profile: record.Context.Profile.Name,
			contextRevision: record.Context.ProjectRevision, explicit: true}, nil
	}
	root := selection.Root
	explicit := root != ""
	if root == "" && len(selection.Roots) > 0 {
		roots := map[string]bool{}
		for _, uri := range selection.Roots {
			path, err := watch.URIPath(uri)
			if err != nil {
				return nil, err
			}
			canonical, err := project.CanonicalPath(path)
			if err != nil {
				return nil, failure(contract.CodeUnavailableRoot, err)
			}
			roots[canonical] = true
		}
		if len(roots) > 1 {
			choices, err := s.Choices(ctx, "")
			if err != nil {
				return nil, err
			}
			return nil, &bridge.SelectionError{Failure: failure(contract.CodeAmbiguousContext, nil), Available: choices}
		}
		for path := range roots {
			root = path
		}
		explicit = true
	}
	if root == "" {
		root = selection.CWD
	}
	if root == "" || !filepath.IsAbs(root) {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	canonical, err := project.CanonicalPath(root)
	if err != nil {
		return nil, failure(contract.CodeUnavailableRoot, err)
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return nil, failure(contract.CodeUnavailableRoot, err)
	}
	projects, err := s.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		project project.Project
		root    string
	}
	var candidates []candidate
	for _, p := range projects {
		roots, err := s.resolver.RoutingRoots(ctx, p, canonical, selection.Profile)
		if err != nil {
			if workspace.Contains(p.ResolvedRoot, canonical) {
				return nil, err
			}
			continue
		}
		for _, root := range roots {
			candidates = append(candidates, candidate{p, root})
		}
	}
	if len(candidates) == 0 {
		if !goMarker(canonical) {
			if !explicit {
				return nil, nil
			}
			return nil, failure(contract.CodeUnavailableRoot, nil)
		}
		return nil, failure(contract.CodeUnknownContext, nil)
	}
	sort.Slice(candidates, func(i, j int) bool { return len(candidates[i].root) > len(candidates[j].root) })
	if len(candidates) > 1 && candidates[0].root == candidates[1].root && candidates[0].project.ID != candidates[1].project.ID {
		return nil, failure(contract.CodeAmbiguousContext, nil)
	}
	p := candidates[0].project
	profile := selection.Profile
	if profile == "" {
		profile = p.DefaultProfile
	}
	return &resolutionTarget{project: p, root: canonical, profile: profile, explicit: explicit}, nil
}

func (s *Service) resolve(ctx context.Context, selection bridge.Selection) (*workspace.Context, error) {
	target, err := s.selectResolution(ctx, selection)
	if err != nil || target == nil {
		return nil, err
	}
	return s.resolveTarget(ctx, selection, *target)
}

func (s *Service) resolveTarget(ctx context.Context, selection bridge.Selection, target resolutionTarget) (*workspace.Context, error) {
	resolve := s.resolver.ResolveSession
	if selection.Indexed || selection.Hybrid {
		resolve = s.resolver.ResolveIndexed
	}
	resolved, err := resolve(ctx, target.project, target.root, target.profile, s.identity())
	if err != nil {
		if !target.explicit {
			if typed, ok := errors.AsType[*contract.Error](err); ok && typed.Data().Code == contract.CodeUnavailableRoot && !goMarker(target.root) {
				return nil, nil
			}
		}
		return nil, err
	}
	if selection.ContextID != "" && (resolved.ID != selection.ContextID || resolved.ProjectRevision != target.contextRevision) {
		return nil, failure(contract.CodeStaleGeneration, nil)
	}
	if err := s.remember(resolved); err != nil {
		return nil, err
	}
	return &resolved, nil
}

func goMarker(path string) bool {
	for {
		for _, name := range []string{"go.work", "go.mod"} {
			if _, err := os.Stat(filepath.Join(path, name)); err == nil {
				return true
			}
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

const maxContextRecords = 4096

func (s *Service) remember(resolved workspace.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rememberLocked(resolved)
}

// holdResolution protects a record between resolution and manager admission.
// Resident and retiring entries are protected by manager status thereafter.
func (s *Service) holdResolution(resolved workspace.Context) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.rememberLocked(resolved); err != nil {
		return nil, err
	}
	record := s.contexts[resolved.ID]
	record.Pins++
	s.contexts[resolved.ID] = record
	token := record.token
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if record, ok := s.contexts[resolved.ID]; ok && record.token == token {
				record.Pins--
				s.contexts[resolved.ID] = record
			}
		})
	}, nil
}

func (s *Service) rememberLocked(resolved workspace.Context) error {
	record, present := s.contexts[resolved.ID]
	if !present && len(s.contexts) >= maxContextRecords {
		resident := s.residentContexts()
		var oldest string
		var when time.Time
		for id, record := range s.contexts {
			if record.Pins > 0 || resident[id] {
				continue
			}
			if oldest == "" || record.Used.Before(when) {
				oldest, when = id, record.Used
			}
		}
		if oldest == "" {
			return failure(contract.CodeResourceExhausted, nil)
		}
		delete(s.contexts, oldest)
	}
	record.Context, record.Used = resolved, time.Now()
	record.refreshes++
	if record.token == nil {
		record.token = &recordToken{}
	}
	s.contexts[resolved.ID] = record
	return nil
}

func (s *Service) residentContexts() map[string]bool {
	resident := make(map[string]bool)
	for _, status := range s.manager.Status().Contexts {
		resident[status.ContextID] = true
	}
	return resident
}

// forgetRemovedRoots drops what removed worktrees leave behind: the records
// of their contexts and the resolver's bindings for their roots. A context
// whose root is gone cannot resolve again, yet its record would otherwise
// stay until maxContextRecords forces it out. Pinned and resident contexts
// keep their records; the manager retires those first.
func (s *Service) forgetRemovedRoots() {
	type candidate struct {
		id, root  string
		token     *recordToken
		refreshes uint64
	}
	s.mu.Lock()
	candidates := make([]candidate, 0, len(s.contexts))
	for id, record := range s.contexts {
		if record.Pins == 0 && record.Context.Root != "" {
			candidates = append(candidates, candidate{id, record.Context.Root, record.token, record.refreshes})
		}
	}
	s.mu.Unlock()
	var gone []candidate
	for _, c := range candidates {
		if _, err := os.Lstat(c.root); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, c)
		}
	}
	if len(gone) > 0 {
		s.mu.Lock()
		resident := s.residentContexts()
		for _, c := range gone {
			// A record resolved again after the check is kept.
			if record, ok := s.contexts[c.id]; ok && record.token == c.token && record.refreshes == c.refreshes && record.Pins == 0 && !resident[c.id] {
				delete(s.contexts, c.id)
			}
		}
		s.mu.Unlock()
	}
	s.resolver.ForgetRemovedRoots()
}

type checkedBinding struct {
	service  *Service
	resolved workspace.Context
	lease    *manager.Lease
	indexed  bool
}

func (b *checkedBinding) check(ctx context.Context) error {
	return bridge.ShareCallCohortCheck(ctx, func(ctx context.Context) error {
		return b.service.checkResolution(ctx, b.resolved)
	})
}

func (s *Service) checkResolution(ctx context.Context, previous workspace.Context) error {
	p, err := s.registry.Get(ctx, previous.ProjectID)
	if err != nil {
		return failure(contract.CodeUnknownContext, err)
	}
	return s.resolver.Revalidate(ctx, p, previous, s.identity())
}

func (b *checkedBinding) InitializeResult(ctx context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	return b.lease.InitializeResult(ctx)
}

// Catalog lets a connection that lasts for one question ask it at once.
func (b *checkedBinding) Catalog(ctx context.Context) ([]*mcp.Tool, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	return b.lease.Catalog(ctx)
}

func (b *checkedBinding) ListTools(ctx context.Context, params *mcp.ListToolsParams, sequence uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	if err := b.check(ctx); err != nil {
		return nil, manager.Metadata{}, err
	}
	return b.lease.ListTools(ctx, params, sequence)
}
func (b *checkedBinding) CallTool(ctx context.Context, params *mcp.CallToolParams, sequence uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	finish, err := b.service.admitOperation(ctx)
	if err != nil {
		return nil, manager.Metadata{}, err
	}
	defer finish()
	if b.indexed && params != nil && params.Name == indexBatch {
		token, err := indexedSnapshotArgument(params.Arguments)
		if err != nil {
			return nil, manager.Metadata{}, err
		}
		if token != "" {
			p, err := b.service.registry.Get(ctx, b.resolved.ProjectID)
			if err != nil {
				return nil, manager.Metadata{}, err
			}
			if !b.resolved.MatchesRegistration(p) {
				return nil, manager.Metadata{}, failure(contract.CodeStaleGeneration, nil)
			}
			return b.lease.CallSnapshotTool(ctx, params, sequence, token)
		}
	}
	if err := b.check(ctx); err != nil {
		return nil, manager.Metadata{}, err
	}
	return b.lease.CallTool(ctx, params, sequence)
}
func (b *checkedBinding) Release() error { return b.lease.Release() }

// Incomplete lets the bridge tell the client that an answer can miss something.
func (b *checkedBinding) Incomplete() *contract.Incomplete { return b.lease.Incomplete() }
func (b *checkedBinding) PinDelivery(ctx context.Context, metadata manager.Metadata) (context.Context, func(), error) {
	return b.lease.PinDelivery(ctx, metadata)
}

func (s *Service) detach(ctx context.Context, projectID, reason string) (int, error) {
	s.mu.Lock()
	var ids []string
	for id, record := range s.contexts {
		if record.Context.ProjectID == projectID {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	leases := 0
	for _, status := range s.manager.Status().Contexts {
		if status.ProjectID == projectID || slices.Contains(ids, status.ContextID) {
			leases += status.Clients
			if !slices.Contains(ids, status.ContextID) {
				ids = append(ids, status.ContextID)
			}
		}
	}
	var result error
	for _, id := range ids {
		removeErr := s.closeContext(ctx, id)
		result = errors.Join(result, removeErr)
		state := "removed"
		if removeErr != nil {
			state = "retiring"
		}
		s.mu.Lock()
		delete(s.contexts, id)
		s.removed = append(s.removed, RemovedContext{ContextID: id, State: state, Reason: reason})
		if len(s.removed) > 64 {
			s.removed = s.removed[len(s.removed)-64:]
		}
		s.mu.Unlock()
	}
	return leases, result
}

func safeOperation(operation string) string {
	switch operation {
	case "tools/list", "tools/call":
		return operation
	default:
		return "management"
	}
}
func profileNames(p project.Project) []string {
	names := make([]string, 0, len(p.Profiles))
	for name := range p.Profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
func pathRequested(selection bridge.Selection) bool {
	return selection.Root != "" || selection.ContextID != "" || strings.TrimSpace(selection.CWD) != ""
}

// LoadingSince tells when the project in a directory began to load. It
// implements [bridge.LoadingRouter].
func (s *Service) LoadingSince(root string) (since time.Time, loading bool) {
	canonical, err := project.CanonicalPath(root)
	if err != nil {
		return time.Time{}, false
	}
	return s.manager.LoadingSince(canonical)
}
