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
	inputsPolicy  *retainedInputs
	inputRevision string
	// checkoutLinks holds the link rules of the checkout inventory.
	checkoutLinks watch.Options
	// imports says which packages the cross-package search for a method
	// visits.
	imports *importGraph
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
	recent      recentArtifacts
	checkouts   map[string]*checkout
	handoffs    map[*snapshot]struct{}
	retry       *reconcileRetry // Protected by buildSlot.

	dependencyNavigation *dependencyNavigator
	// The sole publication holding buildSlot may borrow this witness after
	// its caller-owned handoff is released.
	publishingExternal *externalWitness
	externalProofs     watch.SharedShallowProofs
	number             uint64
	builds             int
	totals             Work
	// checkHooks, when a test sets it, observes the checks of builds.
	checkHooks *checkHooks
}

type publishRequest struct {
	Checkout      string
	Root          string
	selection     Workspace
	Tags          []string
	Generation    uint64
	inputs        map[string]watch.Fingerprint
	inputRevision string
	inputAliases  bool // A link can decide which packages the Go command finds.
	checkoutInput watch.Snapshot
	previous      watch.Snapshot
	validate      watch.SnapshotValidation
	inspect       func(context.Context, SnapshotLookup)
	observed      ExternalObservation
	goHeaders     bool
}

// Only same-checkout reconciliation can rely on a proven directory link.
// Keep inputAliases authoritative for graph storage and cross-checkout use.
func (p publishRequest) retainLocalMetadata() bool {
	return p.goHeaders && p.inputAliases == p.checkoutInput.GoAliases && p.checkoutInput.CanRetainGoMetadata()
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
	// CheckoutRoot limits symbolic links in local dependencies: a link may
	// name a regular file below it. It does not select any package.
	CheckoutRoot string `json:"-"`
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
		inputRevision: inputs.Revision, inputAliases: inputs.GoAliases, checkoutInput: inputs, goHeaders: goHeaders}, false)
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
func (e *Engine) Reconcile(ctx context.Context, checkout string, generation uint64, previous, inputs watch.Snapshot, observed ExternalObservation, inspect func(context.Context, SnapshotLookup), validate watch.SnapshotValidation) (Publication, error) {
	if inputs.Entries == nil || validate == nil {
		return Publication{}, errors.New("replacement requires checkout validation")
	}
	return e.publish(ctx, publishRequest{Checkout: checkout, Generation: generation, inputs: inputs.Entries,
		inputRevision: inputs.Revision, inputAliases: inputs.GoAliases, checkoutInput: inputs, previous: previous,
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
	retry := e.retry
	e.retry = nil
	var content [sha256.Size]byte
	var contentKnown bool
	if !update && p.inputs != nil && !p.inputAliases {
		content, contentKnown = checkoutContentDigest(p.Root, p.checkoutInput)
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
			content, contentKnown = checkoutContentDigest(p.Root, p.checkoutInput)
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
		moduleRoots: p.selection.ModuleRoots, vendorRoot: p.selection.VendorRoot,
		externalModuleRoots: outsideCheckout(p.Root, p.selection.ModuleRoots),
		sourceRoots:         outsideCheckout(p.Root, p.selection.SourceRoots),
		maxBytes:            e.maxBytes, stats: &stats, checked: make(map[string]struct{}),
		toolchain: e.buildKey, tags: p.Tags, workspace: p.inputs, checkoutInput: p.checkoutInput}
	if p.validate != nil && retry != nil && retry.checkout == p.Checkout && retry.generation == p.Generation {
		builder.retry = retry.payloads
	}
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
	if discovery.external != nil {
		builder.externalScope = discovery.external.options
	}
	exports := newCompilerExportList(discovery.order, discovery.exportListing)
	built, checked, err := e.build(ctx, discovery.order, handoffs, &builder, p.retainLocalMetadata(), exports)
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
	next := &snapshot{base: base, delta: deltaFrom(base, built), checkout: p.Checkout,
		root: p.Root, selection: p.selection, tags: p.Tags, number: generation, content: content, contentKnown: contentKnown,
		external: discovery.external, graph: discovery.graph,
		workspace: discovery.workspace, goHeaders: p.goHeaders, metadata: discovery.metadata, inputRevision: p.inputRevision,
		checkoutLinks: p.checkoutInput.LinkOptions(),
		imports:       newImportGraph(discovery.order), exports: exports, dependencyNavigation: e.dependencyNavigation}
	if p.retainLocalMetadata() && len(discovery.metadata) != 0 {
		next.inputsPolicy = newRetainedInputs(discovery.order)
	}
	if p.inspect != nil {
		p.inspect(ctx, next.lookup)
	}
	if p.validate != nil {
		validate := func(ctx context.Context) error { return p.validate(ctx, next.inputsPolicy.sameInputs) }
		var err error
		if p.observed.speculative {
			err = validate(ctx)
		} else {
			err = verifySuccessor(ctx, next.external, validate)
		}
		if err != nil {
			e.retry = retainReconcileRetry(ctx, p, err, checked)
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
	next.imports = e.shareImports(next.imports)
	for _, pkg := range built {
		retainArtifact(e.artifacts, pkg.artifact)
	}
	e.recent.forgetLive(e.artifacts)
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

// outsideCheckout keeps only roots that are not already covered by the
// checkout. Package keying may check these roots for every dependency file.
func outsideCheckout(checkout string, roots []string) []string {
	var outside []string
	for _, root := range roots {
		if !watch.Within(checkout, root) {
			outside = append(outside, root)
		}
	}
	return outside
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
	cpu := newCPUSlots()
	batch := packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package), artifacts: make(map[string]*artifact),
		sourceImports: make(map[string]packageVersion), readSources: builder.readSources,
		packagePaths: make(map[string]string, len(order)), stats: stats, sizes: e.sizes, layout: e.layout, goHeaders: goHeaders,
		vendorRoot: builder.vendorRoot, checkedPending: make(map[string]*artifact), facts: newFactJobs(cpu)}
	defer func() {
		// The caller publishes and saves the artifacts, so their facts must be
		// complete. A failed build waits as well: the jobs read its types.
		if err := batch.facts.wait(stats); err != nil && resultErr == nil {
			result, checked, resultErr = nil, nil, err
		}
	}()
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
		cpu: cpu, considered: make([]bool, len(order)), restored: make(map[string]*artifact)}
	checks := newDispatcher(ctx, e, order, handoffs, builder, &batch, keys, pending, cpu)
	if exports != nil {
		batch.compilerExport = func(path string) (string, error) {
			export, err := exports.path(ctx, stats, path)
			if err != nil {
				checks.noteExportErr(err)
			}
			return export, err
		}
	}
	batch.completePending = func() error {
		err := pending.complete(ctx, len(order))
		if err != nil {
			checks.noteExportErr(err)
		}
		return err
	}
	batch.checks = checks
	checked, err := checks.run()
	batch.checks = nil
	if err != nil {
		return nil, nil, err
	}
	if err := pending.complete(ctx, len(order)); err != nil {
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
	cpu     cpuSlots
	// considered marks the positions in order that complete has handled, and
	// next is the first position it has not.
	considered []bool
	next       int
	// restored holds, by import path, the artifacts taken from the store.
	restored map[string]*artifact
	// failure is the earliest pending dependency whose completion failed.
	failure *buildFailure
}

// complete handles the packages of order before limit that the build has
// keyed so far. It takes the artifact of each pending dependency without an
// export from the store or checks the dependency from source. Every one of
// them is needed before publication, so the first checker that imports one
// completes them all, in the order of the graph.
func (d *pendingDependencies) complete(ctx context.Context, limit int) error {
	var uncached []packageInput
	var positions []int
	for i := d.next; i < limit; i++ {
		input := d.order[i]
		pkg, keyed := d.set[input.ImportPath]
		if d.considered[i] || !keyed {
			continue
		}
		if pkg.artifact == nil || !pkg.artifact.exportPending {
			d.considered[i] = true
			continue
		}
		if d.exports != nil {
			export, err := d.exports.path(ctx, d.batch.stats, input.ImportPath)
			if err != nil {
				return err
			}
			if export != "" {
				d.considered[i] = true
				continue
			}
		}
		// It has to be checked from source, which parseAhead may now prepare.
		d.considered[i] = true
		input.ExportPending = false
		uncached = append(uncached, input)
		positions = append(positions, i)
	}
	for d.next < len(d.order) && d.considered[d.next] {
		d.next++
	}
	ahead := newParseAhead(d.builder, uncached, d.batch.fset, d.cpu)
	defer ahead.stop()
	for i, input := range uncached {
		if err := ctx.Err(); err != nil {
			return err
		}
		stub := d.set[input.ImportPath].artifact
		restored, err := d.restore(ctx, input, stub)
		if err != nil {
			return d.fail(positions[i], err)
		}
		if restored {
			ahead.hit(i)
			continue
		}
		ahead.miss(i)
		if err := d.batch.checkPending(stub, input.ImportPath, ahead.take(i, d.batch.stats)); err != nil {
			return d.fail(positions[i], fmt.Errorf("check %s: %w", input.ImportPath, err))
		}
	}
	return nil
}

// fail records the failure of the pending dependency at position and returns it.
func (d *pendingDependencies) fail(position int, err error) error {
	if d.failure == nil || position < d.failure.position {
		d.failure = &buildFailure{position: position, err: err}
	}
	return err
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
	e.totals.RecentHits += stats.RecentHits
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

// SameCheckoutInputs proves equivalence against the currently published
// generation's exact source inventory and embed rules.
func (e *Engine) SameCheckoutInputs(checkout string, generation uint64, before, after watch.Snapshot) bool {
	snapshot, err := e.find(Query{Checkout: checkout, Generation: generation})
	return err == nil && before.Revision != "" && before.Revision == snapshot.inputRevision &&
		snapshot.inputsPolicy.sameInputs(before, after)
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
			// The test variant of a package repeats its files. Like gopls,
			// prefer the package without the test files.
			ordinary := name == pkg.canonicalPath(name)
			if occurrence, ok := pkg.artifact.facts.lookup(p.File, p.Offset); ok && (!found || ordinary) {
				selected, selectedPackage, found = occurrence, name, true
				return !ordinary
			}
		}
		return true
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
	var search *methodSearch
	if references {
		var err error
		if search, err = s.searchMethod(ctx, selected.symbol, selectedPackage, selected.instantiated); err != nil {
			return Result{}, err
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
		if references && pkg.workspace {
			path := pkg.canonicalPath(name)
			switch {
			case search != nil:
				matches = append(matches, search.references(name, path, pkg.artifact.facts)...)
			case !selected.instantiated || path == symbolPackage(selected.symbol):
				// gopls cannot name a method of an instantiated type in
				// another package, and searches only its declaring package.
				matches = append(matches, pkg.artifact.facts.references(selected.symbol)...)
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
	if e.retry != nil && e.retry.checkout == checkoutID && e.retry.generation == generation {
		e.retry = nil
	}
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
	if e.persister == nil && e.reuse {
		e.recent.keepDropped(e.artifacts, retained)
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
// live lookup map. RecentArtifacts counts additional entries, and
// RecentHits counts their uses, also included in ArtifactHits. Retiring snapshots
// held for replacement are counted as handoffs. A busy slot can be building
// or releasing a generation.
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
	RecentArtifacts             int              `json:"recentArtifacts"`
	RecentHits                  int              `json:"recentHits"`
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
		RecentArtifacts: len(e.recent.byKey), RecentHits: e.totals.RecentHits,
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
	var methods methodCounts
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
			methods.add(facts.methods.counts())
		case *denseFacts:
			occurrences += int64(len(facts.sites))
			declarations += int64(len(facts.defs))
			refs += int64(facts.refCount)
			postings += int64(facts.postingBytes())
			methods.add(facts.methods.counts())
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
		"recentArtifacts":             len(e.recent.byKey),
		"referencedPayloads":          referenced, "uniquePayloads": len(e.artifacts), "exportPayloadBytes": payloadBytes,
		"pinnedSourceBytes": pinnedBytes,
		"postingsBytes":     postings, "occurrences": occurrences, "declarations": declarations, "references": refs,
		"methodFacts": methods.facts, "methodMemberships": methods.memberships,
		"methodAnonymousUses": methods.anonymousUses, "methodExternalUses": methods.externalUses,
		"methodConcreteUses": methods.concreteUses,
		"methodReceiverSets": methods.receivers, "methodSetEntries": methods.entries,
		"heapAllocBytes": memory.HeapAlloc, "heapInuseBytes": memory.HeapInuse,
		"totalAllocBytes": memory.TotalAlloc}
}
