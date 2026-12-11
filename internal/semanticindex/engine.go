// Package semanticindex owns immutable Go package facts and checkout snapshots.
package semanticindex

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/go-extras/goplsd/internal/watch"
)

// ErrStaleGeneration indicates that the requested checkout generation is unavailable.
var ErrStaleGeneration = errors.New("stale generation")

// ErrUnsupported indicates a query target outside the indexed semantic scope.
var ErrUnsupported = errors.New("unsupported indexed query")

// ErrInputBudget indicates the selected package graph exceeded its input budget.
var ErrInputBudget = errors.New("indexed input exceeds its byte budget")

// ErrInputsChanged indicates that a package graph could not be verified during loading.
var ErrInputsChanged = errors.New("indexed inputs changed during loading")

type binding struct {
	artifact    *artifact
	workspace   bool
	packagePath string
}

func (b binding) canonicalPath(name string) string {
	if b.packagePath != "" {
		return b.packagePath
	}
	if path, _, variant := strings.Cut(name, " ["); variant {
		return path
	}
	return name
}

type packageSet map[string]binding

type packageSnapshot struct {
	base, delta packageSet
}

func (s packageSnapshot) each(visit func(binding) bool) {
	s.eachPackage(func(_ string, pkg binding) bool { return visit(pkg) })
}

func (s packageSnapshot) eachPackage(visit func(string, binding) bool) {
	for name, pkg := range s.base {
		if _, replaced := s.delta[name]; !replaced && !visit(name, pkg) {
			return
		}
	}
	for name, pkg := range s.delta {
		if pkg.artifact != nil && !visit(name, pkg) {
			return
		}
	}
}

func (s packageSnapshot) materialize() packageSet {
	packages := make(packageSet, len(s.base)+len(s.delta))
	maps.Copy(packages, s.base)
	for name, pkg := range s.delta {
		if pkg.artifact == nil {
			delete(packages, name)
		} else {
			packages[name] = pkg
		}
	}
	return packages
}

func deltaFrom(base, current packageSet) packageSet {
	var delta packageSet
	for name, previous := range base {
		if current[name] != previous {
			if delta == nil {
				delta = make(packageSet)
			}
			delta[name] = current[name]
		}
	}
	for name, pkg := range current {
		if _, exists := base[name]; !exists {
			if delta == nil {
				delta = make(packageSet)
			}
			delta[name] = pkg
		}
	}
	return delta
}

type snapshot struct {
	packageSnapshot

	checkout      string
	root          string
	selection     Workspace
	tags          []string
	number        uint64
	content       [sha256.Size]byte
	contentKnown  bool
	external      *externalWitness
	graph         [sha256.Size]byte
	workspace     [sha256.Size]byte
	goHeaders     bool
	metadata      []byte
	inputRevision string
	// exports holds the compiler exports of deferred dependency artifacts,
	// as the listing of this or a later build verified them.
	exports *compilerExportList

	dependencyNavigation *dependencyNavigator
}

type checkout struct {
	current  uint64
	versions map[uint64]*snapshot
}

// Engine shares package facts across immutable snapshots of compatible checkouts.
type Engine struct {
	goPath      string
	buildKey    string
	persister   *Persister
	owner       *persistOwner // identifies this engine to persister; see Close
	reuse       bool
	tests       bool
	layout      string
	buildSlot   chan struct{}
	environment []string
	sizes       types.Sizes
	maxBytes    int64
	maxFiles    int
	mu          sync.RWMutex
	base        packageSet
	artifacts   map[string]*artifact
	checkouts   map[string]*checkout
	handoffs    map[*snapshot]struct{}

	dependencyNavigation *dependencyNavigator
	// The sole publication holding buildSlot may borrow this witness after
	// its caller-owned handoff is released.
	publishingExternal *externalWitness
	externalProofs     watch.SharedShallowProofs
	number             uint64
	builds             int
	totals             Work
}

type publishRequest struct {
	Checkout      string
	Root          string
	selection     Workspace
	Tags          []string
	Generation    uint64
	inputs        map[string]watch.Fingerprint
	inputRevision string
	inputAliases  bool
	checkoutInput watch.Snapshot
	previous      watch.Snapshot
	validate      func(context.Context) error
	inspect       func(context.Context, SnapshotLookup)
	observed      ExternalObservation
	goHeaders     bool
}

// Config fixes the compiler environment for all checkouts in the Engine.
// The caller supplies a key for the complete, validated build profile.
type Config struct {
	GoExecutable  string
	BuildKey      string
	Environment   []string
	MaxInputBytes int64
	MaxInputFiles int
	Reuse         bool
	Tests         bool
	Layout        string
	// Persister, when set on a reusing engine, restores package artifacts
	// that are missing from memory and saves the ones this engine checks.
	// The caller closes it after the engine is no longer used; see also
	// Engine.Close.
	Persister *Persister
}

// New constructs an empty index and takes a copy of the launch environment.
func New(config Config) *Engine {
	environment := slices.Clone(config.Environment)
	if environment == nil {
		environment = os.Environ()
	}
	return &Engine{
		goPath: config.GoExecutable, buildKey: config.BuildKey, layout: config.Layout, reuse: config.Reuse, tests: config.Tests,
		persister:   config.Persister,
		environment: environment, maxBytes: config.MaxInputBytes, maxFiles: config.MaxInputFiles, buildSlot: make(chan struct{}, 1),
		artifacts: make(map[string]*artifact), checkouts: make(map[string]*checkout), owner: new(persistOwner),
		totals: Work{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)},
	}
}

// Close tells the engine's persister that the engine is no longer used. The
// persister then releases the artifacts it keeps for a retry of this
// engine's refused saves, so they do not outlive the engine; their packages
// are type-checked again after the next restart. Close never waits for the
// persister or its store, and a second call does nothing more. A
// publication after Close still saves its packages, but the persister keeps
// none of them for a retry.
func (e *Engine) Close() {
	if e.persister != nil {
		e.persister.forget(e.owner)
	}
}

// Publication identifies a built snapshot and the work charged to its build.
type Publication struct {
	Checkout   string   `json:"checkout"`
	Generation uint64   `json:"generation"`
	Tags       []string `json:"tags"`
	Work       Work     `json:"work"`
}

// Attach builds and publishes a new checkout.
func (e *Engine) Attach(ctx context.Context, checkout, root string, tags []string) (Publication, error) {
	return e.publish(ctx, publishRequest{Checkout: checkout, Root: root, Tags: tags}, false)
}

// Workspace identifies the Go workspace and main module directories selected
// by the resolver. An empty File selects the ordinary single-module path.
type Workspace struct {
	File              string // Effective GOWORK path used by the Go command.
	Declaration       string // Canonical identity of the observed go.work file.
	ModuleRoots       []string
	ModulePaths       []string // Go's directory spellings, in ModuleRoots order when aliases are present.
	VendorRoot        string
	SourceRoots       []string
	ExcludedRoots     []string
	FilterDirectories bool
}

// observes reports whether the checkout inventory of root covers path. Besides
// the root it covers the source directories that the resolver selected with it:
// the vendor directory, go.work modules, and modules that a local replace
// directive selects, which may all lie outside the root.
func (w Workspace) observes(root, path string) bool {
	return watch.Within(root, path) || w.VendorRoot != "" && watch.Within(w.VendorRoot, path) ||
		slices.ContainsFunc(w.SourceRoots, func(source string) bool { return watch.Within(source, path) })
}

// ContainsExternalSource checks a canonical path against the selected main
// modules and vendored sources that may lie outside the checkout.
func (w Workspace) ContainsExternalSource(path string) bool {
	if w.VendorRoot != "" && watch.Within(w.VendorRoot, path) && !watch.Within(path, w.VendorRoot) {
		return true
	}
	return w.File != "" && slices.ContainsFunc(w.ModuleRoots, func(root string) bool {
		return watch.Within(root, path) && !watch.Within(path, root)
	})
}

// SourceLocation resolves a file name stored in indexed facts. An external
// name requires an absolute path in a selected source directory.
func (w Workspace) SourceLocation(root, name string) (string, bool) {
	if external, ok := strings.CutPrefix(name, "external:"); ok {
		path := filepath.FromSlash(external)
		return path, filepath.IsAbs(path) && filepath.Clean(path) == path && w.ContainsExternalSource(path)
	}
	path := filepath.FromSlash(name)
	return filepath.Join(root, path), path != "." && filepath.IsLocal(path) && filepath.Clean(path) == path
}

// AttachObserved builds from the manager's immutable checkout inventory. The
// manager must validate the checkout and the external witness before serving
// the generation. Cache misses verify source bytes before parsing.
func (e *Engine) AttachObserved(ctx context.Context, checkout, root string, tags []string, inputs watch.Snapshot, goHeaders bool, workspace Workspace) (Publication, error) {
	if inputs.Entries == nil {
		return Publication{}, errors.New("observed attach requires checkout inputs")
	}
	if len(workspace.ModulePaths) != 0 && len(workspace.ModulePaths) != len(workspace.ModuleRoots) {
		return Publication{}, errors.New("workspace module paths do not match selected roots")
	}
	if workspace.Declaration == "" {
		workspace.Declaration = workspace.File
	}
	workspace.ModuleRoots = slices.Clone(workspace.ModuleRoots)
	workspace.ModulePaths = slices.Clone(workspace.ModulePaths)
	workspace.SourceRoots = slices.Clone(workspace.SourceRoots)
	workspace.ExcludedRoots = slices.Clone(workspace.ExcludedRoots)
	return e.publish(ctx, publishRequest{Checkout: checkout, Root: root, Tags: tags, selection: workspace, inputs: inputs.Entries,
		inputRevision: inputs.Revision, inputAliases: inputs.HasAliases, checkoutInput: inputs, goHeaders: goHeaders}, false)
}

// HoldForReplacement retains the current package facts and input witness for a
// caller-owned handoff. It leaves query and release rules for the checkout in
// effect. New builds still verify package keys and input contents.
func (e *Engine) HoldForReplacement(checkoutID string) (release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	live := e.checkouts[checkoutID]
	if !e.reuse || live == nil || live.current == 0 {
		return nil
	}
	prior := *live.versions[live.current]
	if e.handoffs == nil {
		e.handoffs = make(map[*snapshot]struct{})
	}
	e.handoffs[&prior] = struct{}{}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if _, held := e.handoffs[&prior]; !held {
			return
		}
		delete(e.handoffs, &prior)
		e.closeExternalIfUnusedLocked(prior.external)
	}
}

// Update publishes a successor to the expected current generation.
// A nil tags slice preserves the previous build tags.
func (e *Engine) Update(ctx context.Context, checkout string, generation uint64, tags []string) (Publication, error) {
	return e.publish(ctx, publishRequest{Checkout: checkout, Generation: generation, Tags: tags}, true)
}

// Reconcile validates the successor before replacing an unpinned generation.
// The caller must fence the predecessor's deliveries and cancel admission of
// requests that still name it. The optional inspector runs before validation;
// its lookup and result must remain private until both proofs succeed. The
// callback must complete its lookups before returning.
func (e *Engine) Reconcile(ctx context.Context, checkout string, generation uint64, previous, inputs watch.Snapshot, observed ExternalObservation, inspect func(context.Context, SnapshotLookup), validate func(context.Context) error) (Publication, error) {
	if inputs.Entries == nil || validate == nil {
		return Publication{}, errors.New("replacement requires checkout validation")
	}
	return e.publish(ctx, publishRequest{Checkout: checkout, Generation: generation, inputs: inputs.Entries,
		inputRevision: inputs.Revision, inputAliases: inputs.HasAliases, checkoutInput: inputs, previous: previous,
		observed: observed, validate: validate, inspect: inspect}, true)
}

// SnapshotLookup queries the private, fully analyzed candidate during Reconcile.
// The bound checkout and generation are supplied by the engine.
type SnapshotLookup func(context.Context, Query, bool) (Result, error)

// Query identifies a source position by file name and UTF-8 byte offset.
// It accepts checkout-relative names and absolute paths in selected main modules.
type Query struct {
	Checkout           string `json:"checkout"`
	Generation         uint64 `json:"generation"`
	Historical         bool   `json:"historical"`
	File               string `json:"file"`
	Offset             int    `json:"offset"`
	IncludeDeclaration bool   `json:"includeDeclaration"`
}

// Result carries exact locations and the snapshot that supplied them.
type Result struct {
	Checkout   string
	Generation uint64
	Tags       []string
	Historical bool
	Locations  []Span
	// DependencyDeclaration marks the one verified, read-only dependency
	// location that may be outside the workspace's ordinary source roots.
	DependencyDeclaration string `json:"-"`
}

func (e *Engine) ownBuild(ctx context.Context) error {
	select {
	case e.buildSlot <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-e.buildSlot
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) publish(ctx context.Context, p publishRequest, update bool) (Publication, error) {
	if err := e.ownBuild(ctx); err != nil {
		return Publication{}, err
	}
	defer func() { <-e.buildSlot }()
	var content [sha256.Size]byte
	var contentKnown bool
	if !update && p.inputs != nil && !p.inputAliases {
		content, contentKnown = checkoutContentDigest(p.Root, p.inputs)
	}
	e.mu.Lock()
	live := e.checkouts[p.Checkout]
	var prior *snapshot
	if update {
		if live == nil || live.current == 0 || p.Generation != live.current {
			e.mu.Unlock()
			return Publication{}, ErrStaleGeneration
		}
		prior = live.versions[live.current]
		p.Root = prior.root
		p.selection = prior.selection
		p.goHeaders = prior.goHeaders && p.inputs != nil
		if p.Tags == nil {
			p.Tags = prior.tags
		}
		if p.inputs != nil && !p.inputAliases {
			content, contentKnown = checkoutContentDigest(p.Root, p.inputs)
		}
	} else if live != nil {
		e.mu.Unlock()
		return Publication{}, errors.New("checkout already exists")
	}
	p.Tags = normalizedTags(p.Tags)
	handoffs := slices.Collect(maps.Keys(e.handoffs))
	base, generation := e.base, e.number+1
	if prior == nil {
		for _, handoff := range handoffs {
			if handoff.root == p.Root && slices.Equal(handoff.tags, p.Tags) && (prior == nil || handoff.number > prior.number) {
				prior = handoff
			}
		}
	}
	if prior == nil && contentKnown {
		for _, candidate := range e.checkouts {
			for _, snap := range candidate.versions {
				if snap.contentKnown && snap.content == content && snap.goHeaders == p.goHeaders &&
					len(snap.metadata) != 0 && slices.Equal(snap.tags, p.Tags) &&
					(prior == nil || snap.number > prior.number) {
					prior = snap
				}
			}
		}
	}
	if prior != nil && prior.external != nil {
		e.publishingExternal = prior.external
		defer func() {
			e.mu.Lock()
			e.publishingExternal = nil
			e.closeExternalIfUnusedLocked(prior.external)
			e.mu.Unlock()
		}()
	}
	e.mu.Unlock()
	if p.Checkout == "" || !filepath.IsAbs(p.Root) {
		return Publication{}, errors.New("checkout and absolute root are required")
	}
	if p.Root != filepath.Clean(p.Root) {
		return Publication{}, errors.New("checkout root is noncanonical")
	}
	actual, err := filepath.EvalSymlinks(p.Root)
	if err != nil || actual != p.Root {
		return Publication{}, errors.New("checkout root is unavailable or noncanonical")
	}
	if err := e.prepareTypeSizes(ctx, p.Root); err != nil {
		return Publication{}, err
	}
	stats := Work{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)}
	builder := keyBuilder{ctx: ctx, root: p.Root, workspaceFile: p.selection.File, workspaceDeclaration: p.selection.Declaration,
		moduleRoots: p.selection.ModuleRoots, vendorRoot: p.selection.VendorRoot, sourceRoots: p.selection.SourceRoots,
		maxBytes: e.maxBytes, stats: &stats, checked: make(map[string]struct{}),
		toolchain: e.buildKey, tags: p.Tags, workspace: p.inputs, checkoutInput: p.checkoutInput}
	if !e.reuse {
		builder.namespace = p.Checkout
	}
	discovery, err := e.discover(ctx, p, prior, &builder)
	if err != nil {
		return Publication{}, err
	}
	externalRetained := false
	defer func() {
		if externalRetained || discovery.external == nil {
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.closeExternalIfUnusedLocked(discovery.external)
	}()
	defer discovery.exportListing.stop()
	stats.ExternalBytes, stats.ExternalHashedBytes = discovery.inputs.Bytes, discovery.inputs.HashedBytes
	builder.external = discovery.inputs.Entries
	exports := newCompilerExportList(discovery.order, discovery.exportListing)
	built, checked, err := e.build(ctx, discovery.order, handoffs, &builder, p.goHeaders && !p.inputAliases, exports)
	if err != nil {
		return Publication{}, err
	}
	complete, err := exports.settle(ctx, &stats)
	if err != nil {
		return Publication{}, err
	}
	if complete != nil {
		if err := retainCompleteOrder(&discovery, complete, &stats); err != nil {
			return Publication{}, err
		}
	}
	if deferredArtifacts(built) {
		exports.seal()
	} else {
		// Every dependency artifact names its own export.
		exports = nil
	}
	if base == nil && e.reuse {
		base = built
	}
	next := &snapshot{packageSnapshot: packageSnapshot{base: base, delta: deltaFrom(base, built)}, checkout: p.Checkout,
		root: p.Root, selection: p.selection, tags: p.Tags, number: generation, content: content, contentKnown: contentKnown,
		external: discovery.external, graph: discovery.graph,
		workspace: discovery.workspace, goHeaders: p.goHeaders, metadata: discovery.metadata, inputRevision: p.inputRevision,
		exports: exports, dependencyNavigation: e.dependencyNavigation}
	if p.inspect != nil {
		p.inspect(ctx, next.lookup)
	}
	if p.validate != nil {
		var err error
		if p.observed.speculative {
			err = p.validate(ctx)
		} else {
			err = verifySuccessor(ctx, next.external, p.validate)
		}
		if err != nil {
			return Publication{}, err
		}
	}
	if err := p.selection.verifyVendorModulePaths(); err != nil {
		return Publication{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Publication{}, err
	}
	next.external = e.shareWitness(next.external)
	for _, pkg := range built {
		retainArtifact(e.artifacts, pkg.artifact)
	}
	if len(checked) > 0 {
		e.persister.save(e.owner, checked)
	}
	e.keepGraph(p, prior, discovery)
	e.base = base
	e.number = next.number
	if live == nil {
		live = &checkout{versions: make(map[uint64]*snapshot)}
		e.checkouts[p.Checkout] = live
	}
	live.versions[e.number] = next
	live.current = e.number
	if p.validate != nil {
		removedExternal := live.versions[p.Generation].external
		delete(live.versions, p.Generation)
		e.pruneArtifacts()
		e.closeExternalIfUnusedLocked(removedExternal)
	}
	externalRetained = true
	e.addMetrics(stats)
	return Publication{Checkout: p.Checkout, Generation: e.number, Tags: slices.Clone(p.Tags), Work: stats}, nil
}

// build returns the package set and the artifacts it type-checked that a
// persister may save.
func (e *Engine) build(ctx context.Context, order []packageInput, handoffs []*snapshot, builder *keyBuilder, goHeaders bool,
	exports *compilerExportList,
) (result packageSet, checked []*artifact, resultErr error) {
	declaration, sum := filepath.Join(builder.root, "go.mod"), filepath.Join(builder.root, "go.sum")
	if builder.workspaceFile != "" {
		declaration, sum = builder.workspaceDeclaration, builder.workspaceFile+".sum"
	}
	if err := builder.verifyDeclaration(declaration, false); err != nil {
		return nil, nil, err
	}
	if err := builder.verifyDeclaration(sum, true); err != nil {
		return nil, nil, err
	}
	if builder.vendorRoot != "" {
		// Go checks the marker against the module declarations before returning
		// a graph. Verify its observed bytes or absence before publication.
		if err := builder.verifyDeclaration(filepath.Join(builder.vendorRoot, "modules.txt"), true); err != nil {
			return nil, nil, err
		}
	}
	stats := builder.stats
	batch := packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package), artifacts: make(map[string]*artifact),
		sourceImports: make(map[string]packageVersion), readSources: builder.readSources,
		packagePaths: make(map[string]string, len(order)), stats: stats, sizes: e.sizes, layout: e.layout, goHeaders: goHeaders,
		vendorRoot: builder.vendorRoot, checkedPending: make(map[string]*artifact), facts: newFactJobs()}
	defer func() {
		// The caller publishes and saves the artifacts, so their facts must be
		// complete. A failed build waits as well: the jobs read its types.
		if err := batch.facts.wait(stats); err != nil && resultErr == nil {
			result, checked, resultErr = nil, nil, err
		}
	}()
	// The checker reports an import failure as text, so a failed export list
	// is kept to return ErrInputsChanged or a cancellation as itself.
	var exportErr error
	if exports != nil {
		batch.compilerExport = func(path string) (string, error) {
			export, err := exports.path(ctx, stats, path)
			if err != nil && exportErr == nil {
				exportErr = err
			}
			return export, err
		}
	}
	for _, input := range order {
		path, err := packagePath(input)
		if err != nil {
			return nil, nil, err
		}
		batch.packagePaths[input.ImportPath] = path
	}
	keys := make(map[string]string, len(order))
	set := make(packageSet, len(order))
	pending := &pendingDependencies{engine: e, builder: builder, batch: &batch, exports: exports, order: order, set: set,
		restored: make(map[string]*artifact)}
	batch.completePending = func() error {
		err := pending.complete(ctx)
		if err != nil && exportErr == nil {
			exportErr = err
		}
		return err
	}
	ahead := newParseAhead(builder, order, batch.fset)
	defer ahead.stop()
	for i, input := range order {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		version, err := builder.version(input, keys)
		if err != nil {
			return nil, nil, err
		}
		key := version.key
		payload := e.artifacts[key]
		if payload == nil {
			payload = handoffArtifact(handoffs, input.ImportPath, key)
		}
		persist := e.persister != nil && e.reuse
		// A dependency outside the checkout is loaded from its compiler
		// export, which the store never holds, so looking it up could only miss.
		compilerExport := input.DepOnly && (input.Export != "" || input.ExportPending) && !builder.observes(input.Dir)
		if payload == nil && persist && !compilerExport {
			payload = e.persister.restore(ctx, key, stats)
			if err := pinRestored(builder, payload, version); err != nil {
				return nil, nil, err
			}
		}
		if payload == nil {
			stats.Misses++
			reason := "new-package"
			if !e.reuse {
				reason = "isolated-package"
			} else if old := e.base[input.ImportPath].artifact; old != nil {
				reason = "dependency"
				if old.local != version.local {
					reason = "local-input"
				}
			}
			stats.MissReasons[reason]++
			if compilerExport {
				payload = &artifact{key: version.key, local: version.local, compilerExport: input.Export,
					exportPending: input.ExportPending}
				batch.sourceImports[input.ImportPath] = version
			} else {
				ahead.miss(i)
				if parsed := ahead.take(i, stats); parsed != nil {
					version.sources, version.files = parsed.sources, parsed.files
				} else if err := builder.readSources(version.sources); err != nil {
					return nil, nil, err
				}
				payload, err = batch.check(version)
				if err != nil {
					if exportErr != nil {
						return nil, nil, exportErr
					}
					return nil, nil, fmt.Errorf("check %s: %w", input.ImportPath, err)
				}
			}
			payload.dependency = builder.dependencySource(input)
			api, known := batch.apiDigests[input.ImportPath]
			payload.importerKey, err = version.importerKey(api, known, stats)
			if err != nil {
				return nil, nil, err
			}
			// A compiler export names a build cache file that may be trimmed
			// before the next daemon starts, so only checked facts persist.
			if persist && payload.compilerExport == "" && !payload.exportPending {
				checked = append(checked, payload)
			}
		} else {
			ahead.hit(i)
			stats.Hits++
			if payload.sourceExports || payload.compilerExport != "" || payload.exportPending {
				// Facts still match. Only a checker importing this package needs its source.
				batch.sourceImports[input.ImportPath] = version
			}
		}
		keys[input.ImportPath] = payload.importerKey
		batch.artifacts[input.ImportPath] = payload
		set[input.ImportPath] = binding{artifact: payload, workspace: !input.DepOnly,
			packagePath: batch.packagePaths[input.ImportPath]}
	}
	if err := pending.complete(ctx); err != nil {
		return nil, nil, err
	}
	// These pending dependencies were checked from source because the build
	// cache held no export for them.
	for _, path := range slices.Sorted(maps.Keys(batch.checkedPending)) {
		pkg := set[path]
		pkg.artifact = batch.checkedPending[path]
		set[path] = pkg
		if e.persister != nil && e.reuse {
			checked = append(checked, pkg.artifact)
		}
	}
	for path, payload := range pending.restored {
		pkg := set[path]
		pkg.artifact = payload
		set[path] = pkg
	}
	return set, checked, nil
}

// pendingDependencies completes the pending dependencies of a build that have
// no compiler export, so the build publishes no stub that a later build would
// check from source the dependency may no longer hold.
type pendingDependencies struct {
	engine  *Engine
	builder *keyBuilder
	batch   *packageBatch
	exports *compilerExportList
	order   []packageInput
	set     packageSet
	// next is the first position in order that was not considered yet.
	next int
	// restored holds, by import path, the artifacts taken from the store.
	restored map[string]*artifact
}

// complete handles the packages of order that the build has keyed so far. It
// takes the artifact of each pending dependency without an export from the
// store or checks the dependency from source. Every one of them is needed
// before publication, so the first checker that imports one completes them
// all, in the order of the graph.
func (d *pendingDependencies) complete(ctx context.Context) error {
	var uncached []packageInput
	for ; d.next < len(d.order); d.next++ {
		input := d.order[d.next]
		pkg, keyed := d.set[input.ImportPath]
		if !keyed {
			break
		}
		if pkg.artifact == nil || !pkg.artifact.exportPending {
			continue
		}
		if d.exports != nil {
			export, err := d.exports.path(ctx, d.batch.stats, input.ImportPath)
			if err != nil {
				return err
			}
			if export != "" {
				continue
			}
		}
		// It has to be checked from source, which parseAhead may now prepare.
		input.ExportPending = false
		uncached = append(uncached, input)
	}
	ahead := newParseAhead(d.builder, uncached, d.batch.fset)
	defer ahead.stop()
	for i, input := range uncached {
		if err := ctx.Err(); err != nil {
			return err
		}
		stub := d.set[input.ImportPath].artifact
		restored, err := d.restore(ctx, input, stub)
		if err != nil {
			return err
		}
		if restored {
			ahead.hit(i)
			continue
		}
		ahead.miss(i)
		if err := d.batch.checkPending(stub, input.ImportPath, ahead.take(i, d.batch.stats)); err != nil {
			return fmt.Errorf("check %s: %w", input.ImportPath, err)
		}
	}
	return nil
}

// restore replaces stub with the checked artifact that the store holds for
// it, if any.
func (d *pendingDependencies) restore(ctx context.Context, input packageInput, stub *artifact) (bool, error) {
	if d.engine.persister == nil || !d.engine.reuse {
		return false, nil
	}
	payload := d.engine.persister.restore(ctx, stub.key, d.batch.stats)
	if payload == nil {
		return false, nil
	}
	// The build keyed every pending stub; its version is not charged again.
	version, ok := d.batch.sourceImports[input.ImportPath]
	if !ok {
		return false, fmt.Errorf("pending dependency %s has no source", input.ImportPath)
	}
	if err := pinRestored(d.builder, payload, version); err != nil {
		return false, err
	}
	if payload.dependency == nil {
		payload.dependency = stub.dependency
	}
	d.batch.artifacts[input.ImportPath] = payload
	d.restored[input.ImportPath] = payload
	return true, nil
}

// pinRestored reads and pins the source of a restored package outside the
// checkout that only its source can export, while the build's inventory
// still vouches for it; see artifact.pinned.
func pinRestored(builder *keyBuilder, payload *artifact, version packageVersion) error {
	if payload == nil || !payload.sourceExports || !strings.HasPrefix(version.identity.Directory, "external:") {
		return nil
	}
	if err := builder.readSources(version.sources); err != nil {
		return err
	}
	payload.pinned = pinSources(version.sources)
	return nil
}

func handoffArtifact(handoffs []*snapshot, importPath, key string) *artifact {
	for _, prior := range handoffs {
		pkg, changed := prior.delta[importPath]
		if !changed {
			pkg = prior.base[importPath]
		}
		if pkg.artifact != nil && pkg.artifact.key == key {
			return pkg.artifact
		}
	}
	return nil
}

func (e *Engine) addMetrics(stats Work) {
	e.builds++
	e.totals.MetadataJobs += stats.MetadataJobs
	e.totals.MetadataMatches += stats.MetadataMatches
	e.totals.MetadataReuses += stats.MetadataReuses
	e.totals.SpeculativeReuses += stats.SpeculativeReuses
	e.totals.ExternalInputBorrows += stats.ExternalInputBorrows
	e.totals.ExternalReuses += stats.ExternalReuses
	e.totals.LogicalBytesRead += stats.LogicalBytesRead
	e.totals.ObservedKeyBytes += stats.ObservedKeyBytes
	e.totals.ExternalBytes += stats.ExternalBytes
	e.totals.ExternalHashedBytes += stats.ExternalHashedBytes
	e.totals.BytesHashed += stats.BytesHashed
	e.totals.Parses += stats.Parses
	e.totals.TypeChecks += stats.TypeChecks
	e.totals.CompilerExportLoads += stats.CompilerExportLoads
	e.totals.CompilerExportBytes += stats.CompilerExportBytes
	e.totals.StoredGraphs += stats.StoredGraphs
	e.totals.StoredGraphMisses += stats.StoredGraphMisses
	e.totals.ExportsDeferred += stats.ExportsDeferred
	e.totals.ExportsListed += stats.ExportsListed
	e.totals.ExportsUncached += stats.ExportsUncached
	e.totals.Hits += stats.Hits
	e.totals.Misses += stats.Misses
	e.totals.StoreHits += stats.StoreHits
	e.totals.StoreMisses += stats.StoreMisses
	e.totals.StoreErrors += stats.StoreErrors
	e.totals.SerialBytes += stats.SerialBytes
	e.totals.FactBytes += stats.FactBytes
	for reason, count := range stats.MissReasons {
		e.totals.MissReasons[reason] += count
	}
	for stage, elapsed := range stats.StageNanos {
		e.totals.StageNanos[stage] += elapsed
	}
}

func (e *Engine) find(p Query) (*snapshot, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	live := e.checkouts[p.Checkout]
	if live == nil || !p.Historical && live.current != p.Generation {
		return nil, ErrStaleGeneration
	}
	snapshot := live.versions[p.Generation]
	if snapshot == nil {
		return nil, ErrStaleGeneration
	}
	return snapshot, nil
}

// Lookup finds a definition or exact references in the selected snapshot.
func (e *Engine) Lookup(ctx context.Context, p Query, references bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	snapshot, err := e.find(p)
	if err != nil {
		return Result{}, err
	}
	result, err := snapshot.lookup(ctx, p, references)
	if err == nil && !p.Historical {
		if _, err := e.find(p); err != nil {
			return Result{}, err
		}
	}
	return result, err
}

func (s *snapshot) lookup(ctx context.Context, p Query, references bool) (Result, error) {
	if filepath.IsAbs(p.File) {
		path := filepath.Clean(p.File)
		if !s.selection.ContainsExternalSource(path) {
			return Result{}, ErrUnsupported
		}
		p.File = logical(s.root, path)
	}
	path, ok := s.selection.SourceLocation(s.root, p.File)
	if !ok || p.Offset < 0 {
		return Result{}, errors.New("invalid query source")
	}
	if s.selection.VendorRoot != "" && watch.Within(s.selection.VendorRoot, path) {
		return Result{}, ErrUnsupported
	}
	var selected selectedOccurrence
	var selectedPackage string
	var found bool
	s.eachPackage(func(name string, pkg binding) bool {
		if ctx.Err() != nil {
			return false
		}
		if pkg.workspace && pkg.artifact.facts != nil {
			selected, found = pkg.artifact.facts.lookup(p.File, p.Offset)
			if found {
				selectedPackage = pkg.canonicalPath(name)
			}
		}
		return !found
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !found || !selected.supported {
		return Result{}, ErrUnsupported
	}
	definitionSymbol := selected.symbol
	if !references && selected.definition != "" {
		definitionSymbol = selected.definition
	}
	targets := map[string]struct{}{selected.symbol: {}}
	originOnlyPackage := ""
	if references {
		declaringPackage, _, declared := strings.Cut(selected.symbol, "\x00")
		if selected.instantiated {
			if declared && selectedPackage != declaringPackage {
				// Native gopls resolves direct and corresponding local uses
				// from the declaration, but skips its cross-package search
				// when the imported instance has no object path.
				originOnlyPackage = declaringPackage
			}
		}
		var method methodFact
		var isMethod bool
		s.each(func(pkg binding) bool {
			if pkg.artifact.facts != nil {
				method, isMethod = pkg.artifact.facts.method(selected.symbol)
			}
			return !isMethod
		})
		if isMethod {
			if reason := firstMethodRefusal(method.descriptor.refusal, method.receiver.refusal); reason != methodSupported {
				if err := ctx.Err(); err != nil {
					return Result{}, err
				}
				return Result{}, fmt.Errorf("%w: method correspondence cannot prove %s", ErrUnsupported, reason)
			}
			refusal := methodSupported
			var acceptCorrespondence func(string) bool
			if originOnlyPackage != "" {
				var originFacts []factIndex
				s.eachPackage(func(name string, pkg binding) bool {
					if pkg.workspace && pkg.artifact.facts != nil && pkg.canonicalPath(name) == originOnlyPackage {
						originFacts = append(originFacts, pkg.artifact.facts)
					}
					return ctx.Err() == nil
				})
				acceptCorrespondence = func(symbol string) bool {
					for _, facts := range originFacts {
						if len(facts.references(symbol)) != 0 {
							return true
						}
					}
					return false
				}
			}
			// declaringFacts holds the declaring package and its test
			// variant, which native gopls searches for uses of every
			// corresponding method.
			var declaringFacts []factIndex
			s.eachPackage(func(name string, pkg binding) bool {
				if ctx.Err() != nil {
					return false
				}
				if pkg.workspace && pkg.artifact.facts != nil {
					if declared && pkg.canonicalPath(name) == declaringPackage {
						declaringFacts = append(declaringFacts, pkg.artifact.facts)
					}
					corresponding, reason := pkg.artifact.facts.correspondingMethods(method, acceptCorrespondence)
					if reason != methodSupported {
						refusal = reason
						return false
					}
					for _, symbol := range corresponding {
						targets[symbol] = struct{}{}
					}
				}
				return true
			})
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			for _, facts := range declaringFacts {
				if refusal != methodSupported {
					break
				}
				refusal = facts.anonymousUseRefusal(method, targets)
			}
			if refusal != methodSupported {
				return Result{}, fmt.Errorf("%w: method correspondence cannot prove %s", ErrUnsupported, refusal)
			}
		}
	}
	var matches []Span
	var def *Span
	s.eachPackage(func(name string, pkg binding) bool {
		if ctx.Err() != nil {
			return false
		}
		if pkg.artifact.facts == nil {
			return true
		}
		if loc, ok := pkg.artifact.facts.definition(definitionSymbol); ok {
			def = &loc
		}
		if references && pkg.workspace && (originOnlyPackage == "" || pkg.canonicalPath(name) == originOnlyPackage) {
			for symbol := range targets {
				matches = append(matches, pkg.artifact.facts.references(symbol)...)
			}
		}
		return true
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var externalDeclaration string
	if def == nil && (!references || p.IncludeDeclaration) {
		decl, ok, err := s.dependencyDefinition(ctx, definitionSymbol)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{}, fmt.Errorf("%w: definition is outside the indexed source", ErrUnsupported)
		}
		def, externalDeclaration = &decl, decl.File
	}
	if def != nil && (!references || p.IncludeDeclaration) {
		matches = append(matches, *def)
	}
	slices.SortFunc(matches, func(a, b Span) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.StartLine, b.StartLine),
			cmp.Compare(a.StartColumn, b.StartColumn), cmp.Compare(a.EndLine, b.EndLine),
			cmp.Compare(a.EndColumn, b.EndColumn))
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{Checkout: s.checkout, Generation: s.number, Tags: slices.Clone(s.tags),
		Historical: p.Historical, Locations: slices.Compact(matches), DependencyDeclaration: externalDeclaration}, nil
}

// dropUnusedBase runs under the builder slot and mutex. Queries use an immutable
// snapshot, so publish replacement views and leave existing readers alone.
func (e *Engine) dropUnusedBase() {
	if len(e.base) == 0 {
		return
	}
	counts := make(map[string]int)
	total := 0
	var oldest *snapshot
	for _, live := range e.checkouts {
		for _, snap := range live.versions {
			total++
			if oldest == nil || snap.number < oldest.number {
				oldest = snap
			}
			for name := range snap.delta {
				if _, exists := e.base[name]; exists {
					counts[name]++
				}
			}
		}
	}
	var removed []string
	for name, count := range counts {
		if count == total {
			removed = append(removed, name)
		}
	}
	if len(removed) == 0 {
		return
	}
	rebase := len(removed) == len(e.base)
	if rebase {
		e.base = oldest.materialize()
	} else {
		e.base = maps.Clone(e.base)
		for _, name := range removed {
			delete(e.base, name)
		}
	}
	for _, live := range e.checkouts {
		for generation, snap := range live.versions {
			updated := *snap
			updated.base = e.base
			if rebase {
				updated.delta = deltaFrom(e.base, snap.materialize())
			} else {
				cloned := false
				for _, name := range removed {
					if pkg := snap.delta[name]; pkg.artifact == nil {
						if !cloned {
							updated.delta = maps.Clone(snap.delta)
							cloned = true
						}
						delete(updated.delta, name)
					}
				}
			}
			live.versions[generation] = &updated
		}
	}
}

// Release drops an explicitly owned snapshot and prunes unreferenced facts.
func (e *Engine) Release(ctx context.Context, checkoutID string, generation uint64) error {
	if err := e.ownBuild(ctx); err != nil {
		return err
	}
	defer func() { <-e.buildSlot }()
	e.mu.Lock()
	defer e.mu.Unlock()
	live := e.checkouts[checkoutID]
	if live == nil || live.versions[generation] == nil {
		return ErrStaleGeneration
	}
	releasedExternal := live.versions[generation].external
	delete(live.versions, generation)
	if live.current == generation {
		live.current = 0
	}
	if len(live.versions) == 0 {
		delete(e.checkouts, checkoutID)
	}
	e.pruneArtifacts()
	e.closeExternalIfUnusedLocked(releasedExternal)
	return nil
}

// pruneArtifacts runs with both the build slot and the engine mutex held.
func (e *Engine) pruneArtifacts() {
	if len(e.checkouts) == 0 {
		e.base = nil
	} else {
		e.dropUnusedBase()
	}
	retained := make(map[string]*artifact)
	for _, pkg := range e.base {
		retainArtifact(retained, pkg.artifact)
	}
	for _, live := range e.checkouts {
		for _, snap := range live.versions {
			for _, pkg := range snap.delta {
				if pkg.artifact != nil {
					retainArtifact(retained, pkg.artifact)
				}
			}
		}
	}
	e.artifacts = retained
}

// retainArtifact records payload under its key. Snapshots may hold a pending
// stub and the artifact that replaced it under one key; later builds reuse
// the replacement, which needs no export and no source read.
func retainArtifact(retained map[string]*artifact, payload *artifact) {
	if current := retained[payload.key]; current != nil && !current.exportPending && payload.exportPending {
		return
	}
	retained[payload.key] = payload
}

// Ownership reports counts for the retained index. Artifact entries count the
// engine lookup map. Retiring snapshots held for replacement are counted as
// handoffs. A busy slot can be building or releasing a generation.
type Ownership struct {
	Checkouts                   int              `json:"checkouts"`
	Snapshots                   int              `json:"snapshots"`
	ArtifactEntries             int              `json:"artifactEntries"`
	Handoffs                    int              `json:"handoffs"`
	BusySlots                   int              `json:"busySlots"`
	MetadataJobs                int              `json:"metadataJobs"`
	MetadataMatches             int              `json:"metadataMatches"`
	MetadataReuses              int              `json:"metadataReuses"`
	SpeculativeReuses           int              `json:"speculativeMetadataReuses"`
	ExternalInputBorrows        int              `json:"externalInputBorrows"`
	RetainedGraphBytes          int              `json:"retainedGraphBytes"`
	RetainedExternalSets        int              `json:"retainedExternalInventories"`
	RetainedExternalFiles       int              `json:"retainedExternalFiles"`
	RetainedExternalBytes       int              `json:"retainedExternalBytes"`
	DependencyDeclarationMemos  int              `json:"dependencyDeclarationMemos"`
	DependencyDeclarationSpans  int              `json:"dependencyDeclarationSpans"`
	DependencyCacheChargeBytes  int              `json:"dependencyDeclarationCacheChargeBytes"`
	ArtifactHits                int              `json:"artifactHits"`
	StoreHits                   int              `json:"storeHits"`
	StoreMisses                 int              `json:"storeMisses"`
	StoreErrors                 int              `json:"storeErrors"`
	TypeChecks                  int              `json:"typeChecks"`
	CompilerExportLoads         int              `json:"compilerExportLoads"`
	CompilerExportBytes         int64            `json:"compilerExportBytes"`
	StoredGraphs                int              `json:"storedGraphs"`
	StoredGraphMisses           int              `json:"storedGraphMisses"`
	ExportsDeferred             int              `json:"compilerExportsDeferred"`
	ExportsListed               int              `json:"compilerExportsListed"`
	ExportsUncached             int              `json:"compilerExportsUncached"`
	ExternalBytes               int64            `json:"externalBytes"`
	ExternalHashedBytes         int64            `json:"externalHashedBytes"`
	ExternalGoCandidates        int              `json:"externalGoCandidates"`
	ExternalReuses              int              `json:"externalObservationReuses"`
	ExternalObservations        int64            `json:"externalObservations"`
	ExternalObservedHashedBytes int64            `json:"externalObservedHashedBytes"`
	ExternalObservedReusedBytes int64            `json:"externalObservedReusedBytes"`
	StageNanos                  map[string]int64 `json:"stageNanos,omitempty"`
}

func (e *Engine) Ownership() Ownership {
	e.mu.RLock()
	defer e.mu.RUnlock()
	status := Ownership{Checkouts: len(e.checkouts), ArtifactEntries: len(e.artifacts),
		Handoffs: len(e.handoffs), BusySlots: len(e.buildSlot), MetadataJobs: e.totals.MetadataJobs,
		MetadataMatches: e.totals.MetadataMatches, MetadataReuses: e.totals.MetadataReuses,
		SpeculativeReuses:    e.totals.SpeculativeReuses,
		ExternalInputBorrows: e.totals.ExternalInputBorrows,
		ArtifactHits:         e.totals.Hits, TypeChecks: e.totals.TypeChecks,
		StoreHits: e.totals.StoreHits, StoreMisses: e.totals.StoreMisses, StoreErrors: e.totals.StoreErrors,
		CompilerExportLoads: e.totals.CompilerExportLoads, CompilerExportBytes: e.totals.CompilerExportBytes,
		StoredGraphs: e.totals.StoredGraphs, StoredGraphMisses: e.totals.StoredGraphMisses,
		ExportsDeferred: e.totals.ExportsDeferred, ExportsListed: e.totals.ExportsListed, ExportsUncached: e.totals.ExportsUncached,
		ExternalReuses: e.totals.ExternalReuses,
		ExternalBytes:  e.totals.ExternalBytes, ExternalHashedBytes: e.totals.ExternalHashedBytes}
	status.StageNanos = maps.Clone(e.totals.StageNanos)
	status.DependencyDeclarationMemos, status.DependencyDeclarationSpans, status.DependencyCacheChargeBytes = e.dependencyNavigation.ownership()
	retainedExternal := make(map[*externalWitness]struct{})
	countExternal := func(witness *externalWitness) {
		if witness == nil {
			return
		}
		if _, counted := retainedExternal[witness]; counted {
			return
		}
		retainedExternal[witness] = struct{}{}
		status.ExternalObservations += witness.observationScans.Load()
		status.ExternalObservedHashedBytes += witness.observationHashedBytes.Load()
		status.ExternalObservedReusedBytes += witness.observationReusedBytes.Load()
		if len(witness.inputs) == 0 {
			return
		}
		status.RetainedExternalSets++
		status.RetainedExternalFiles += witness.inputFiles
		status.RetainedExternalBytes += cap(witness.inputs)
	}
	for _, live := range e.checkouts {
		status.Snapshots += len(live.versions)
		for _, snap := range live.versions {
			status.RetainedGraphBytes += cap(snap.metadata)
			if snap.external != nil {
				status.ExternalGoCandidates += len(snap.external.options.GoCandidates)
			}
			countExternal(snap.external)
		}
	}
	for snap := range e.handoffs {
		status.RetainedGraphBytes += cap(snap.metadata)
		countExternal(snap.external)
	}
	return status
}

// Stats returns the current ownership and accumulated build measurements.
func (e *Engine) Stats() any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var payloadBytes, pinnedBytes, generations, deltas, referenced, postings, occurrences, declarations, refs int64
	var methodFacts, methodMemberships, methodAnonymousUses, methodReceiverSets, methodSetEntries int64
	for _, payload := range e.artifacts {
		payloadBytes += int64(len(payload.exports))
		for _, src := range payload.pinned {
			pinnedBytes += int64(len(src.data))
		}
		switch facts := payload.facts.(type) {
		case *plainFacts:
			declarations += int64(len(facts.defs))
			for _, file := range facts.byFile {
				occurrences += int64(len(file))
			}
			for _, list := range facts.refs {
				refs += int64(len(list))
			}
			indexed, memberships, anonymousUses, receivers, entries := facts.methods.counts()
			methodFacts += indexed
			methodMemberships += memberships
			methodAnonymousUses += anonymousUses
			methodReceiverSets += receivers
			methodSetEntries += entries
		case *denseFacts:
			occurrences += int64(len(facts.sites))
			declarations += int64(len(facts.defs))
			refs += int64(facts.refCount)
			postings += int64(facts.postingBytes())
			indexed, memberships, anonymousUses, receivers, entries := facts.methods.counts()
			methodFacts += indexed
			methodMemberships += memberships
			methodAnonymousUses += anonymousUses
			methodReceiverSets += receivers
			methodSetEntries += entries
		}
	}
	liveKeys := make(map[string]struct{})
	const mapBytes = 128 // Conservative accounting allowance for each map header or entry.
	var snapshotMetadata, maxCheckoutMetadata int
	sharedBaseMetadata := mapBytes
	for name := range e.base {
		sharedBaseMetadata += mapBytes + len(name)
	}
	for name, checkout := range e.checkouts {
		checkoutMetadata := int(unsafe.Sizeof(*checkout)) + 2*mapBytes + len(name)
		for _, generation := range checkout.versions {
			generations++
			deltas += int64(len(generation.delta))
			checkoutMetadata += int(unsafe.Sizeof(*generation)) + 2*mapBytes + len(generation.checkout) + len(generation.root) + cap(generation.metadata)
			for _, tag := range generation.tags {
				checkoutMetadata += int(unsafe.Sizeof(tag)) + len(tag)
			}
			for name := range generation.delta {
				checkoutMetadata += mapBytes + len(name)
			}
			generation.each(func(pkg binding) bool {
				liveKeys[pkg.artifact.key] = struct{}{}
				referenced++
				return true
			})
		}
		snapshotMetadata += checkoutMetadata
		maxCheckoutMetadata = max(maxCheckoutMetadata, checkoutMetadata)
	}
	var unreferencedBase int
	var unreferencedBaseExports int64
	for _, pkg := range e.base {
		if _, live := liveKeys[pkg.artifact.key]; !live {
			unreferencedBase++
			unreferencedBaseExports += int64(len(pkg.artifact.exports))
		}
	}
	total := e.totals
	total.StageNanos = maps.Clone(e.totals.StageNanos)
	total.MissReasons = maps.Clone(e.totals.MissReasons)
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return map[string]any{"work": total, "builds": e.builds, "liveCheckouts": len(e.checkouts),
		"generations": generations, "basePackages": len(e.base), "deltaEntries": deltas, "replacementHandoffs": len(e.handoffs),
		"snapshotMetadataEstimateBytes": snapshotMetadata, "maxCheckoutMetadataEstimateBytes": maxCheckoutMetadata,
		"sharedBaseMetadataEstimateBytes": sharedBaseMetadata,
		"liveUniquePayloads":              len(liveKeys), "unreferencedBasePayloads": unreferencedBase,
		"unreferencedBaseExportBytes": unreferencedBaseExports,
		"referencedPayloads":          referenced, "uniquePayloads": len(e.artifacts), "exportPayloadBytes": payloadBytes,
		"pinnedSourceBytes": pinnedBytes,
		"postingsBytes":     postings, "occurrences": occurrences, "declarations": declarations, "references": refs,
		"methodFacts": methodFacts, "methodMemberships": methodMemberships, "methodAnonymousUses": methodAnonymousUses,
		"methodReceiverSets": methodReceiverSets, "methodSetEntries": methodSetEntries,
		"heapAllocBytes": memory.HeapAlloc, "heapInuseBytes": memory.HeapInuse,
		"totalAllocBytes": memory.TotalAlloc}
}
