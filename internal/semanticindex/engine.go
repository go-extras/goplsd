// Package semanticindex owns immutable Go package facts and checkout snapshots.
package semanticindex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"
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
	artifact  *artifact
	workspace bool
}

type packageSet map[string]binding

type packageSnapshot struct {
	base, delta packageSet
}

func (s packageSnapshot) each(visit func(binding) bool) {
	for name, pkg := range s.base {
		if _, replaced := s.delta[name]; !replaced && !visit(pkg) {
			return
		}
	}
	for _, pkg := range s.delta {
		if pkg.artifact != nil && !visit(pkg) {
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
	checkout string
	root     string
	tags     []string
	number   uint64
	external *externalWitness
}

type checkout struct {
	current  uint64
	versions map[uint64]*snapshot
}

// Engine shares package facts across immutable snapshots of compatible checkouts.
type Engine struct {
	goPath      string
	buildKey    string
	reuse       bool
	layout      string
	buildSlot   chan struct{}
	environment []string
	maxBytes    int64
	maxFiles    int
	mu          sync.RWMutex
	base        packageSet
	artifacts   map[string]*artifact
	checkouts   map[string]*checkout
	handoffs    map[*packageSnapshot]struct{}
	number      uint64
	builds      int
	totals      Work
}

type publishRequest struct {
	Checkout   string
	Root       string
	Tags       []string
	Generation uint64
	inputs     map[string]watch.Fingerprint
	validate   func(context.Context) error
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
	Layout        string
}

// New constructs an empty index and takes a copy of the launch environment.
func New(config Config) *Engine {
	return &Engine{
		goPath: config.GoExecutable, buildKey: config.BuildKey, layout: config.Layout, reuse: config.Reuse,
		environment: slices.Clone(config.Environment), maxBytes: config.MaxInputBytes, maxFiles: config.MaxInputFiles, buildSlot: make(chan struct{}, 1),
		artifacts: make(map[string]*artifact), checkouts: make(map[string]*checkout),
		totals: Work{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)},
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

// AttachObserved builds from the manager's immutable checkout inventory. The
// manager must validate the checkout and the external witness before serving
// the generation. Cache misses verify source bytes before parsing.
func (e *Engine) AttachObserved(ctx context.Context, checkout, root string, tags []string, inputs watch.Snapshot) (Publication, error) {
	if inputs.Entries == nil {
		return Publication{}, errors.New("observed attach requires checkout inputs")
	}
	return e.publish(ctx, publishRequest{Checkout: checkout, Root: root, Tags: tags, inputs: inputs.Entries}, false)
}

// HoldForReplacement retains the current package facts for a caller-owned
// handoff. It leaves query and release rules for the checkout in effect. A
// new build must derive and match the complete key before reusing a fact.
func (e *Engine) HoldForReplacement(checkoutID string) (release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	live := e.checkouts[checkoutID]
	if !e.reuse || live == nil || live.current == 0 {
		return nil
	}
	prior := live.versions[live.current].packageSnapshot
	if e.handoffs == nil {
		e.handoffs = make(map[*packageSnapshot]struct{})
	}
	e.handoffs[&prior] = struct{}{}
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.handoffs, &prior)
	}
}

// Update publishes a successor to the expected current generation.
// A nil tags slice preserves the previous build tags.
func (e *Engine) Update(ctx context.Context, checkout string, generation uint64, tags []string) (Publication, error) {
	return e.publish(ctx, publishRequest{Checkout: checkout, Generation: generation, Tags: tags}, true)
}

// Reconcile validates the successor before replacing an unpinned generation.
// The caller must fence the predecessor's deliveries and cancel admission of
// requests that still name it. A failed validation preserves the old snapshot.
func (e *Engine) Reconcile(ctx context.Context, checkout string, generation uint64, inputs watch.Snapshot, validate func(context.Context) error) (Publication, error) {
	if inputs.Entries == nil || validate == nil {
		return Publication{}, errors.New("replacement requires checkout validation")
	}
	return e.publish(ctx, publishRequest{Checkout: checkout, Generation: generation, inputs: inputs.Entries, validate: validate}, true)
}

// Query identifies a source position by checkout-relative filename and UTF-8 byte offset.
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
	e.mu.RLock()
	live := e.checkouts[p.Checkout]
	if update {
		if live == nil || live.current == 0 || p.Generation != live.current {
			e.mu.RUnlock()
			return Publication{}, ErrStaleGeneration
		}
		prior := live.versions[live.current]
		p.Root = prior.root
		if p.Tags == nil {
			p.Tags = prior.tags
		}
	} else if live != nil {
		e.mu.RUnlock()
		return Publication{}, errors.New("checkout already exists")
	}
	e.mu.RUnlock()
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
	p.Tags = normalizedTags(p.Tags)
	stats := Work{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)}
	built, external, err := e.build(ctx, p, &stats)
	if err != nil {
		return Publication{}, err
	}
	if p.validate != nil {
		current, err := external.current(ctx)
		if err != nil {
			return Publication{}, err
		}
		if !current {
			return Publication{}, ErrInputsChanged
		}
		if err := p.validate(ctx); err != nil {
			return Publication{}, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Publication{}, err
	}
	external = e.shareWitness(external)
	for _, pkg := range built {
		e.artifacts[pkg.artifact.key] = pkg.artifact
	}
	if e.base == nil && e.reuse {
		e.base = built
	}
	set := packageSnapshot{base: e.base, delta: deltaFrom(e.base, built)}
	e.number++
	if live == nil {
		live = &checkout{versions: make(map[uint64]*snapshot)}
		e.checkouts[p.Checkout] = live
	}
	live.versions[e.number] = &snapshot{set, p.Checkout, p.Root, p.Tags, e.number, external}
	live.current = e.number
	if p.validate != nil {
		delete(live.versions, p.Generation)
		e.pruneArtifacts()
	}
	e.addMetrics(stats)
	return Publication{Checkout: p.Checkout, Generation: e.number, Tags: slices.Clone(p.Tags), Work: stats}, nil
}

func (e *Engine) build(ctx context.Context, p publishRequest, stats *Work) (packageSet, *externalWitness, error) {
	e.mu.RLock()
	handoffs := slices.Collect(maps.Keys(e.handoffs))
	e.mu.RUnlock()
	start := time.Now()
	order, err := packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.maxBytes, stats)
	if err != nil {
		return nil, nil, err
	}
	if len(order) == 0 {
		return nil, nil, errors.New("empty package graph")
	}
	stats.elapsed("discovery", start)
	var external *externalWitness
	var inputs watch.Snapshot
	if e.maxFiles > 0 {
		start := time.Now()
		external, inputs, err = externalInputs(ctx, p.Root, order, e.maxFiles, e.maxBytes)
		stats.elapsed("external-inventory", start)
		if err != nil {
			return nil, nil, err
		}
		if external != nil {
			confirmed, err := packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.maxBytes, stats)
			if err != nil {
				return nil, nil, err
			}
			if !reflect.DeepEqual(order, confirmed) {
				return nil, nil, ErrInputsChanged
			}
		}
	}
	builder := keyBuilder{ctx: ctx, root: p.Root, maxBytes: e.maxBytes, stats: stats, checked: make(map[string]struct{}),
		toolchain: e.buildKey, tags: p.Tags, workspace: p.inputs, external: inputs.Entries}
	if err := builder.verifyDeclaration(filepath.Join(p.Root, "go.mod"), false); err != nil {
		return nil, nil, err
	}
	if err := builder.verifyDeclaration(filepath.Join(p.Root, "go.sum"), true); err != nil {
		return nil, nil, err
	}
	if !e.reuse {
		builder.namespace = p.Checkout
	}
	batch := packageBatch{token.NewFileSet(), make(map[string]*types.Package), make(map[string]*artifact), stats, e.layout}
	keys := make(map[string]string, len(order))
	set := make(packageSet, len(order))
	for _, input := range order {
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
			if err := builder.readSources(version.sources); err != nil {
				return nil, nil, err
			}
			payload, err = batch.check(version)
			if err != nil {
				return nil, nil, fmt.Errorf("check %s: %w", input.ImportPath, err)
			}
		} else {
			stats.Hits++
		}
		keys[input.ImportPath] = key
		batch.artifacts[input.ImportPath] = payload
		set[input.ImportPath] = binding{payload, !input.DepOnly}
	}
	return set, external, nil
}

func handoffArtifact(handoffs []*packageSnapshot, importPath, key string) *artifact {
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
	e.totals.LogicalBytesRead += stats.LogicalBytesRead
	e.totals.ObservedKeyBytes += stats.ObservedKeyBytes
	e.totals.BytesHashed += stats.BytesHashed
	e.totals.Parses += stats.Parses
	e.totals.TypeChecks += stats.TypeChecks
	e.totals.Hits += stats.Hits
	e.totals.Misses += stats.Misses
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
	if !filepath.IsLocal(p.File) || filepath.ToSlash(filepath.Clean(p.File)) != p.File || p.Offset < 0 {
		return Result{}, errors.New("invalid query source")
	}
	var selected occurrence
	var found bool
	snapshot.each(func(pkg binding) bool {
		if ctx.Err() != nil {
			return false
		}
		if pkg.workspace && pkg.artifact.facts != nil {
			selected, found = pkg.artifact.facts.lookup(p.File, p.Offset)
		}
		return !found
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !found || !selected.supported {
		return Result{}, ErrUnsupported
	}
	var matches []Span
	var def *Span
	mapped := false
	snapshot.each(func(pkg binding) bool {
		if ctx.Err() != nil {
			return false
		}
		if pkg.artifact.facts == nil {
			return true
		}
		if pkg.artifact.facts.hasMappedLocation(selected.symbol) {
			mapped = true
			return false
		}
		if loc, ok := pkg.artifact.facts.definition(selected.symbol); ok {
			def = &loc
		}
		if references && pkg.workspace {
			matches = append(matches, pkg.artifact.facts.references(selected.symbol)...)
		}
		return true
	})
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if mapped {
		return Result{}, fmt.Errorf("%w: source-mapped symbol", ErrUnsupported)
	}
	if def == nil {
		return Result{}, fmt.Errorf("%w: definition is outside the indexed source", ErrUnsupported)
	}
	if !references || p.IncludeDeclaration {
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
	if !p.Historical {
		if _, err := e.find(p); err != nil {
			return Result{}, err
		}
	}
	return Result{Checkout: snapshot.checkout, Generation: snapshot.number, Tags: slices.Clone(snapshot.tags),
		Historical: p.Historical, Locations: slices.Compact(matches)}, nil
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
	delete(live.versions, generation)
	if live.current == generation {
		live.current = 0
	}
	if len(live.versions) == 0 {
		delete(e.checkouts, checkoutID)
	}
	e.pruneArtifacts()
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
		retained[pkg.artifact.key] = pkg.artifact
	}
	for _, live := range e.checkouts {
		for _, snap := range live.versions {
			for _, pkg := range snap.delta {
				if pkg.artifact != nil {
					retained[pkg.artifact.key] = pkg.artifact
				}
			}
		}
	}
	e.artifacts = retained
}

// Stats returns the current ownership and accumulated build measurements.
func (e *Engine) Stats() any {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var payloadBytes, generations, deltas, referenced, postings, occurrences, declarations, refs int64
	for _, payload := range e.artifacts {
		payloadBytes += int64(len(payload.exports))
		switch facts := payload.facts.(type) {
		case *plainFacts:
			declarations += int64(len(facts.defs))
			for _, file := range facts.byFile {
				occurrences += int64(len(file))
			}
			for _, list := range facts.refs {
				refs += int64(len(list))
			}
		case *denseFacts:
			occurrences += int64(len(facts.sites))
			declarations += int64(len(facts.defs))
			refs += int64(facts.refCount)
			postings += int64(facts.postingBytes())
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
			checkoutMetadata += int(unsafe.Sizeof(*generation)) + 2*mapBytes + len(generation.checkout) + len(generation.root)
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
		"postingsBytes": postings, "occurrences": occurrences, "declarations": declarations, "references": refs,
		"heapAllocBytes": memory.HeapAlloc, "heapInuseBytes": memory.HeapInuse,
		"totalAllocBytes": memory.TotalAlloc}
}
