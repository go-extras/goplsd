package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const indexedPrefix = "index-"

func indexedKey(contextID string) string { return indexedPrefix + contextID }
func isIndexedShard(key string) bool     { return strings.HasPrefix(key, indexedPrefix) }

func indexedSpec(resolved workspace.Context, spec manager.Spec) (manager.Spec, error) {
	profile := resolved.Profile
	switch profile.GOOS + "/" + profile.GOARCH {
	case "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64":
	default:
		return manager.Spec{}, contract.NewIndexProfileError("the saved-file index supports targets linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, and windows/amd64")
	}
	if profile.CGO != "0" {
		return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires CGO_ENABLED=0")
	}
	switch profile.ModuleMode {
	case "readonly":
	case "vendor":
		spec.IndexVendorRoot = resolved.VendorRoot
	default:
		return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires -mod=readonly or -mod=vendor")
	}
	if err := validateIndexSettings(profile.Settings); err != nil {
		return manager.Spec{}, err
	}
	if resolved.WorkspaceFile == "" {
		if profile.GOWORK != "off" || len(resolved.Modules) != 1 || resolved.Modules[0].Directory != resolved.Root {
			return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires one main module at the checkout root when GOWORK=off")
		}
	} else {
		if resolved.WorkspaceUsesSiblingCheckout() {
			return manager.Spec{}, contract.NewIndexProfileError("the saved-file index excludes modules in sibling Git worktrees")
		}
		if !slices.ContainsFunc(resolved.Modules, func(module workspace.Module) bool {
			return workspace.Contains(resolved.Checkout.Root, module.Directory)
		}) {
			return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires a main module in the selected checkout")
		}
		spec.IndexWorkspaceFile, spec.IndexWorkspaceDecl = profile.GOWORK, resolved.WorkspaceFile
		for i, module := range resolved.Modules {
			if module.LoaderDirectory != "" {
				if spec.IndexModulePaths == nil {
					spec.IndexModulePaths = slices.Clone(spec.ModuleRoots)
				}
				spec.IndexModulePaths[i] = module.LoaderDirectory
			}
		}
	}
	var goflags string
	featureKey := project.ArchitectureFeatureKey(profile.GOARCH)
	for _, input := range profile.Environment {
		key, value, _ := strings.Cut(input, "=")
		switch key {
		case "GOFLAGS":
			if value != "" && value != "-mod=readonly" && value != "-mod=vendor" {
				return manager.Spec{}, contract.NewIndexProfileError("the saved-file index accepts only -mod=readonly or -mod=vendor in GOFLAGS")
			}
			goflags = value
		case "GOEXPERIMENT", "GOPACKAGESDRIVER":
			if value != "" && (key != "GOPACKAGESDRIVER" || value != "off") {
				return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires standard compiler features and no external package driver")
			}
		case featureKey:
			if _, ok := project.NormalizeArchitectureFeature(profile.GOARCH, value); value != "" && !ok {
				return manager.Spec{}, contract.NewIndexProfileError("the selected " + featureKey + " feature level is outside the saved-file index scope")
			}
		}
	}
	for _, flag := range profile.BuildFlags {
		if flag != "-mod=readonly" && flag != "-mod=vendor" && !strings.HasPrefix(flag, "-tags=") {
			return manager.Spec{}, contract.NewIndexProfileError("the saved-file index supports only build tags, -mod=readonly, and -mod=vendor in build flags")
		}
	}
	tags, err := project.EffectiveBuildTags(profile.BuildFlags, goflags)
	if err != nil {
		return manager.Spec{}, err
	}
	if slices.ContainsFunc(tags, func(tag string) bool { return strings.ContainsAny(tag, ", \t\r\n'") }) {
		return manager.Spec{}, contract.NewIndexProfileError("the saved-file index requires build tags representable as a comma-separated list")
	}
	spec.Key = indexedKey(spec.Key)
	spec.ShardKey = indexedPrefix + spec.ProfileKey
	spec.IndexGOOS, spec.IndexGOARCH = profile.GOOS, profile.GOARCH
	if spec.IndexWorkspaceFile != "" {
		// The absolute GOWORK belongs to the checkout. The index group owns
		// artifacts keyed by the other build inputs and each selected graph.
		env := slices.DeleteFunc(slices.Clone(profile.Environment), func(input string) bool {
			return strings.HasPrefix(input, "GOWORK=")
		})
		profileInputs, err := json.Marshal(struct {
			NativeShard string
			Environment []string
			BuildFlags  []string
			Tests       bool
		}{profile.ShardKey, env, profile.BuildFlags, profile.IndexTests})
		if err != nil {
			return manager.Spec{}, failure(contract.CodeInvalidConfiguration, err)
		}
		spec.ShardKey = fmt.Sprintf("%sworkspace-%x", indexedPrefix, sha256.Sum256(profileInputs))
	}
	spec.Indexed, spec.IndexTags, spec.IndexTests = true, tags, profile.IndexTests
	spec.IndexGoHeaders = resolved.HasDirectGoSDK() && qualifiedLoader(profile.GoVersion)
	return spec, nil
}

// qualifiedLoader reports whether the package loader of this Go release is
// known to select files by their headers alone. Another release gets full
// hashes and no saved package graph. docs/development.md describes how to add
// a release.
func qualifiedLoader(goVersion string) bool {
	switch goVersion {
	case "go1.26.11", "go1.27.4", "go1.27.5":
		return true
	}
	return false
}

// Only directoryFilters changes which sources the index selects. The other
// settings govern native diagnostics, progress messages, or subscriptions.
func validateIndexSettings(settings map[string]json.RawMessage) error {
	for key, value := range settings {
		switch key {
		case "directoryFilters", "fileWatcher":
			// Project validation and workspace resolution check these settings.
		case "verboseWorkDoneProgress":
			var enabled *bool
			if err := json.Unmarshal(value, &enabled); err != nil || enabled == nil {
				return contract.NewIndexProfileError("the saved-file index requires a boolean verboseWorkDoneProgress setting")
			}
		case "diagnosticsDelay":
			var setting string
			if err := json.Unmarshal(value, &setting); err != nil {
				return contract.NewIndexProfileError("the saved-file index requires a duration string for diagnosticsDelay")
			}
			if delay, err := time.ParseDuration(setting); err != nil || delay < 0 {
				return contract.NewIndexProfileError("the saved-file index requires a nonnegative diagnosticsDelay duration")
			}
		default:
			return contract.NewIndexProfileError(fmt.Sprintf("the saved-file index does not support the gopls setting %q", key))
		}
	}
	return nil
}

type indexGroup struct {
	engine   *semanticindex.Engine
	sessions map[string]*indexedSession
	epoch    uint64
	users    int
}

// The manager owns all indexed leases. Groups live while they have a session
// or a bounded replacement handoff.
type indexPool struct {
	persister *semanticindex.Persister
	// storeUnavailable says why the configured artifact store is not used.
	storeUnavailable string
	mu               sync.Mutex
	groups           map[string]*indexGroup
	handoffSlots     chan struct{}
	epoch            uint64
	maxBytes         int64
	maxFiles         int
	maxResultBytes   int
}

type IndexStatus struct {
	Groups int `json:"groups"`
	semanticindex.Ownership
	// ArtifactStore reports background saves when the store is enabled.
	ArtifactStore *semanticindex.PersisterStats `json:"artifactStore,omitempty"`
	// ArtifactStoreUnavailable reports a store failure that leaves the
	// service running with in-memory analysis.
	ArtifactStoreUnavailable string `json:"artifactStoreUnavailable,omitempty"`
}

// status samples resident shards. Build counters expire with their shard.
func (p *indexPool) status() IndexStatus {
	p.mu.Lock()
	groups := slices.Collect(maps.Values(p.groups))
	p.mu.Unlock()
	status := IndexStatus{Groups: len(groups), ArtifactStoreUnavailable: p.storeUnavailable}
	if p.persister != nil {
		saved := p.persister.Stats()
		status.ArtifactStore = &saved
	}
	for _, group := range groups {
		owned := group.engine.Ownership()
		status.Checkouts += owned.Checkouts
		status.Snapshots += owned.Snapshots
		status.ArtifactEntries += owned.ArtifactEntries
		status.Handoffs += owned.Handoffs
		status.BusySlots += owned.BusySlots
		status.MetadataJobs += owned.MetadataJobs
		status.MetadataMatches += owned.MetadataMatches
		status.MetadataReuses += owned.MetadataReuses
		status.SpeculativeReuses += owned.SpeculativeReuses
		status.ExternalInputBorrows += owned.ExternalInputBorrows
		status.RetainedGraphBytes += owned.RetainedGraphBytes
		status.RetainedExternalSets += owned.RetainedExternalSets
		status.RetainedExternalFiles += owned.RetainedExternalFiles
		status.RetainedExternalBytes += owned.RetainedExternalBytes
		status.DependencyDeclarationMemos += owned.DependencyDeclarationMemos
		status.DependencyDeclarationSpans += owned.DependencyDeclarationSpans
		status.DependencyCacheChargeBytes += owned.DependencyCacheChargeBytes
		status.ArtifactHits += owned.ArtifactHits
		status.StoreHits += owned.StoreHits
		status.StoreMisses += owned.StoreMisses
		status.StoreErrors += owned.StoreErrors
		status.RecentArtifacts += owned.RecentArtifacts
		status.RecentHits += owned.RecentHits
		status.TypeChecks += owned.TypeChecks
		status.CompilerExportLoads += owned.CompilerExportLoads
		status.CompilerExportBytes += owned.CompilerExportBytes
		status.StoredGraphs += owned.StoredGraphs
		status.StoredGraphMisses += owned.StoredGraphMisses
		status.ExportsDeferred += owned.ExportsDeferred
		status.ExportsListed += owned.ExportsListed
		status.ExportsUncached += owned.ExportsUncached
		status.ExternalBytes += owned.ExternalBytes
		status.ExternalHashedBytes += owned.ExternalHashedBytes
		status.ExternalGoCandidates += owned.ExternalGoCandidates
		status.ExternalReuses += owned.ExternalReuses
		status.ExternalObservations += owned.ExternalObservations
		status.ExternalObservedHashedBytes += owned.ExternalObservedHashedBytes
		status.ExternalObservedReusedBytes += owned.ExternalObservedReusedBytes
		if status.StageNanos == nil {
			status.StageNanos = make(map[string]int64)
		}
		for stage, elapsed := range owned.StageNanos {
			status.StageNanos[stage] += elapsed
		}
	}
	return status
}

func newIndexPool(limits manager.Options, persister *semanticindex.Persister) (*indexPool, error) {
	epoch, err := initialIndexEpoch()
	if err != nil {
		return nil, err
	}
	return &indexPool{persister: persister, groups: make(map[string]*indexGroup), handoffSlots: make(chan struct{}, max(0, limits.MaxInitializations)),
		epoch: epoch, maxFiles: limits.MaxFiles, maxBytes: limits.MaxInventoryBytes, maxResultBytes: limits.MaxResultBytes}, nil
}

// initialIndexEpoch seeds the indexed backend epoch at random, as the native
// pool does. Context IDs are derived from the selection and generations restart
// at one, so a counter that also restarted would give a restarted daemon the
// identity that a client may still hold from before the restart
// (docs/contracts.md). The top bit stays clear, so increments can't wrap to 0.
func initialIndexEpoch() (uint64, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(value[:]) >> 1, nil
}

func (p *indexPool) acquire(spec manager.Spec) *indexGroup {
	p.mu.Lock()
	defer p.mu.Unlock()
	group := p.groups[spec.ShardKey]
	if group == nil {
		p.epoch++
		moduleFlag := "GOFLAGS=-mod=readonly"
		if spec.IndexVendorRoot != "" {
			moduleFlag = "GOFLAGS=-mod=vendor"
		}
		group = &indexGroup{epoch: p.epoch, engine: semanticindex.New(semanticindex.Config{
			GoExecutable: spec.GoExecutable, BuildKey: strings.TrimPrefix(spec.ShardKey, indexedPrefix),
			Environment: append(append([]string{}, spec.Environment...), moduleFlag, "GOPACKAGESDRIVER=off"),
			Reuse:       true, Layout: "postings", Tests: spec.IndexTests, MaxInputBytes: p.maxBytes, MaxInputFiles: p.maxFiles,
			Persister: p.persister,
		}), sessions: make(map[string]*indexedSession)}
		p.groups[spec.ShardKey] = group
	}
	group.users++
	return group
}

func (p *indexPool) release(shard string, group *indexGroup) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releaseLocked(shard, group)
}

func (p *indexPool) releaseLocked(shard string, group *indexGroup) {
	group.users--
	if group.users == 0 {
		delete(p.groups, shard)
		// Nothing uses the engine any more, so the persister may release
		// the refused artifacts it keeps for the engine's retry. Close does
		// not wait for the persister.
		group.engine.Close()
	}
}

// pinReplacement keeps one predecessor's facts in the same profile shard.
// Handoffs consume their own slots and expire when the replacing attach exits.
// A saturated pool continues the ordinary retiring and opening path.
func (p *indexPool) pinReplacement(shard string, ids []string) func() {
	if len(ids) == 0 {
		return nil
	}
	select {
	case p.handoffSlots <- struct{}{}:
	default:
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if group := p.groups[shard]; group != nil {
		for _, id := range ids {
			session := group.sessions[id]
			if session == nil {
				continue
			}
			if release := group.engine.HoldForReplacement(session.checkout); release != nil {
				group.users++
				return func() {
					release()
					p.release(shard, group)
					<-p.handoffSlots
				}
			}
		}
	}
	<-p.handoffSlots
	return nil
}

func (p *indexPool) open(ctx context.Context, spec manager.Spec, generation uint64, inputs watch.Snapshot) (manager.Session, error) {
	group := p.acquire(spec)
	identity := contract.Identity{ContextID: spec.ContextID, BackendEpoch: group.epoch, Generation: generation}
	checkout := fmt.Sprintf("%s/%d", spec.Key, generation)
	var selection semanticindex.Workspace
	if spec.IndexWorkspaceFile != "" || spec.IndexVendorRoot != "" || len(spec.Filters) != 0 || len(spec.ExcludedRoots) != 0 ||
		!slices.Equal(spec.ReadRoots, []string{spec.Root}) {
		selection = semanticindex.Workspace{File: spec.IndexWorkspaceFile, Declaration: spec.IndexWorkspaceDecl,
			ModuleRoots: spec.ModuleRoots, ModulePaths: spec.IndexModulePaths, VendorRoot: spec.IndexVendorRoot,
			SourceRoots: spec.ReadRoots, ExcludedRoots: spec.ExcludedRoots, FilterDirectories: len(spec.Filters) != 0}
	}
	selection.CheckoutRoot = spec.CheckoutRoot
	publication, err := group.engine.AttachObserved(ctx, checkout, spec.Root, spec.IndexTags, inputs, spec.IndexGoHeaders, selection)
	if err != nil {
		p.release(spec.ShardKey, group)
		return nil, indexLoadError(identity, err)
	}
	session := &indexedSession{pool: p, group: group, shard: spec.ShardKey, root: spec.Root, checkout: publication.Checkout,
		goos: spec.IndexGOOS, goarch: spec.IndexGOARCH, tags: slices.Clone(spec.IndexTags), tests: spec.IndexTests,
		mainModules: len(spec.ModuleRoots), selection: selection,
		directiveOptions: watch.Options{Roots: slices.Clone(spec.ReadRoots), ExcludedRoots: slices.Clone(spec.ExcludedRoots),
			Filters: slices.Clone(spec.Filters), FilterRoot: spec.Root},
		done: make(chan struct{}), closing: make(chan struct{}, 1)}
	session.snapshot.Store(&indexedSnapshot{identity: identity, generation: publication.Generation,
		directives: newLineDirectiveInputs(session.directiveOptions, inputs)})
	p.mu.Lock()
	group.sessions[spec.ContextID] = session
	p.mu.Unlock()
	return session, nil
}

func indexLoadError(identity contract.Identity, err error) error {
	code := gocommandguard.PackageLoadCode(err)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = contract.CodeTimeout
	case errors.Is(err, context.Canceled):
		code = contract.CodeCancelled
	case errors.Is(err, semanticindex.ErrInputBudget):
		code = contract.CodeResourceExhausted
	case errors.Is(err, semanticindex.ErrInputsChanged):
		code = contract.CodeNotReady
	case errors.Is(err, semanticindex.ErrStaleGeneration):
		code = contract.CodeStaleGeneration
	default:
		if typed, ok := errors.AsType[*contract.Error](err); ok {
			return typed
		}
	}
	return contract.NewError(code, identity, err)
}

type indexedSnapshot struct {
	identity   contract.Identity
	generation uint64
	// directives is the read authority that line directive mappings and
	// position checks use. It holds the inventory that the generation's
	// checkout proof verifies.
	directives *lineDirectiveInputs
}

type indexedSession struct {
	pool             *indexPool
	group            *indexGroup
	shard            string
	root             string
	checkout         string
	goos             string
	goarch           string
	tags             []string
	tests            bool
	mainModules      int
	selection        semanticindex.Workspace
	directiveOptions watch.Options
	snapshot         atomic.Pointer[indexedSnapshot]
	done             chan struct{}
	closing          chan struct{}
	closeOnce        sync.Once
	closeErr         error // read only after done closes
}

func (s *indexedSession) Identity() contract.Identity { return s.snapshot.Load().identity }
func (s *indexedSession) Done() <-chan struct{}       { return s.done }
func (s *indexedSession) Err() error {
	select {
	case <-s.done:
		return s.closeErr
	default:
		return nil
	}
}

func (s *indexedSession) available(ctx context.Context) error {
	select {
	case <-s.done:
		return contract.NewError(contract.CodeStaleGeneration, s.Identity(), nil)
	default:
		return ctx.Err()
	}
}

func (s *indexedSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	_, current, _, err := s.observeSnapshot(ctx)
	return current, err
}

func (s *indexedSession) ObserveSnapshot(ctx context.Context) (bool, manager.SnapshotReconcile, error) {
	prior, current, observed, err := s.observeSnapshot(ctx)
	if err != nil || !current {
		return current, nil, err
	}
	return true, func(ctx context.Context, generation uint64, previous, before watch.Snapshot, inspect func(context.Context, manager.SnapshotLookup), validate watch.SnapshotValidation) error {
		return s.reconcileSnapshot(ctx, generation, previous, before, prior, observed, inspect, validate)
	}, nil
}

func (s *indexedSession) observeSnapshot(ctx context.Context) (*indexedSnapshot, bool, semanticindex.ExternalObservation, error) {
	if err := s.available(ctx); err != nil {
		return nil, false, semanticindex.ExternalObservation{}, err
	}
	prior := s.snapshot.Load()
	current, observed, err := s.group.engine.ObserveExternal(ctx, s.checkout, prior.generation)
	if typed, ok := errors.AsType[*contract.Error](err); ok && typed.Data().Code == contract.CodeUnavailableRoot {
		return nil, false, semanticindex.ExternalObservation{}, nil // The manager may rebuild against the new graph.
	}
	return prior, current, observed, err
}

func (s *indexedSession) Barrier(ctx context.Context) error {
	// AttachObserved has completed package analysis and a dependency/SDK
	// observation before the session is returned. The manager brackets this
	// call with checkout inventories, so another external scan here would only
	// duplicate the attachment proof. Later requests validate the checkout;
	// build-configuration changes replace the context and attach again.
	return s.available(ctx)
}

func (s *indexedSession) NotifyChanges(ctx context.Context, _ []watch.Event) error {
	return s.available(ctx)
}

func (s *indexedSession) SameSnapshotInputs(before, after watch.Snapshot) bool {
	return s.group.engine.SameCheckoutInputs(s.checkout, s.snapshot.Load().generation, before, after)
}

func (s *indexedSession) Connect(ctx context.Context) (manager.Client, error) {
	if err := s.available(ctx); err != nil {
		return nil, err
	}
	return &indexedClient{session: s, snapshot: s.snapshot.Load()}, nil
}

func (s *indexedSession) ReconcileSnapshot(ctx context.Context, generation uint64, previous, before watch.Snapshot, inspect func(context.Context, manager.SnapshotLookup), validate watch.SnapshotValidation) error {
	return s.reconcileSnapshot(ctx, generation, previous, before, nil, semanticindex.ExternalObservation{}, inspect, validate)
}

func (s *indexedSession) ReconcileSnapshotSpeculative(ctx context.Context, generation uint64, previous, before watch.Snapshot, inspect func(context.Context, manager.SnapshotLookup), validate watch.SnapshotValidation) error {
	return s.reconcileSnapshot(ctx, generation, previous, before, nil, semanticindex.SpeculativeExternalObservation(), inspect, validate)
}

func (s *indexedSession) reconcileSnapshot(ctx context.Context, generation uint64, previous, before watch.Snapshot, expected *indexedSnapshot, observed semanticindex.ExternalObservation, inspect func(context.Context, manager.SnapshotLookup), validate watch.SnapshotValidation) error {
	select {
	case <-s.done:
		return contract.NewError(contract.CodeStaleGeneration, s.Identity(), nil)
	case <-ctx.Done():
		return ctx.Err()
	case s.closing <- struct{}{}:
	}
	defer func() { <-s.closing }()
	if err := s.available(ctx); err != nil {
		return err
	}
	prior := s.snapshot.Load()
	if expected != nil && expected != prior {
		return contract.NewError(contract.CodeStaleGeneration, prior.identity, nil)
	}
	identity := prior.identity
	identity.Generation = generation
	// The successor's mappings read through the successor inventory, which
	// the manager validates after the preview.
	directives := newLineDirectiveInputs(s.directiveOptions, before)
	var prepare func(context.Context, semanticindex.SnapshotLookup)
	if inspect != nil {
		prepare = func(ctx context.Context, lookup semanticindex.SnapshotLookup) {
			inspect(ctx, func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				return s.lookupIndexedTool(ctx, identity, directives, params, lookup)
			})
		}
	}
	publication, err := s.group.engine.Reconcile(ctx, s.checkout, prior.generation, previous, before, observed, prepare, validate)
	if err != nil {
		return indexLoadError(prior.identity, err)
	}
	s.snapshot.Store(&indexedSnapshot{identity: identity, generation: publication.Generation, directives: directives})
	return nil
}

// Close starts one retirement. The manager joins Done even when its
// Close call times out behind a reconciliation or another checkout's
// build. The caller's deadline bounds its wait, not ownership of the
// snapshot or the pool slot.
func (s *indexedSession) Close(ctx context.Context) error {
	s.closeOnce.Do(func() { go s.releaseSnapshot() })
	select {
	case <-s.done:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *indexedSession) releaseSnapshot() {
	s.closing <- struct{}{}
	defer func() { <-s.closing }()
	// Read the generation after acquiring the slot. A reconciliation that
	// was already in flight can publish a successor while Close waits.
	s.closeErr = s.group.engine.Release(context.Background(), s.checkout, s.snapshot.Load().generation)
	p := s.pool
	p.mu.Lock()
	id := s.Identity().ContextID
	if s.group.sessions[id] == s {
		delete(s.group.sessions, id)
	}
	p.releaseLocked(s.shard, s.group)
	p.mu.Unlock()
	close(s.done)
}
