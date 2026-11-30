package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
	"unsafe"
)

var errStaleGeneration = errors.New("stale generation")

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
}

type checkout struct {
	current  uint64
	versions map[uint64]*snapshot
}

type engine struct {
	goPath    string
	buildKey  string
	reuse     bool
	layout    string
	buildMu   sync.Mutex
	mu        sync.RWMutex
	base      packageSet
	artifacts map[string]*artifact
	checkouts map[string]*checkout
	number    uint64
	builds    int
	totals    metrics
}

type params struct {
	Checkout           string   `json:"checkout"`
	Root               string   `json:"root"`
	Tags               []string `json:"tags"`
	Generation         uint64   `json:"generation"`
	Historical         bool     `json:"historical"`
	File               string   `json:"file"`
	Offset             int      `json:"offset"`
	IncludeDeclaration bool     `json:"includeDeclaration"`
}

func (e *engine) publish(ctx context.Context, p params, update bool) (any, error) {
	e.buildMu.Lock()
	defer e.buildMu.Unlock()
	e.mu.RLock()
	live := e.checkouts[p.Checkout]
	if update {
		if live == nil || live.current == 0 || p.Generation != live.current {
			e.mu.RUnlock()
			return nil, errStaleGeneration
		}
		prior := live.versions[live.current]
		p.Root = prior.root
		if p.Tags == nil {
			p.Tags = prior.tags
		}
	} else if live != nil {
		e.mu.RUnlock()
		return nil, errors.New("checkout already exists")
	}
	e.mu.RUnlock()
	if p.Checkout == "" || !filepath.IsAbs(p.Root) {
		return nil, errors.New("checkout and absolute root are required")
	}
	if p.Root != filepath.Clean(p.Root) {
		return nil, errors.New("checkout root is noncanonical")
	}
	actual, err := filepath.EvalSymlinks(p.Root)
	if err != nil || actual != p.Root {
		return nil, errors.New("checkout root is unavailable or noncanonical")
	}
	p.Tags = normalizedTags(p.Tags)
	stats := metrics{StageNanos: make(map[string]int64), MissReasons: make(map[string]int)}
	built, err := e.build(ctx, p, &stats)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	live.versions[e.number] = &snapshot{set, p.Checkout, p.Root, p.Tags, e.number}
	live.current = e.number
	e.addMetrics(stats)
	return map[string]any{"checkout": p.Checkout, "generation": e.number, "tags": p.Tags, "work": stats}, nil
}

func (e *engine) build(ctx context.Context, p params, stats *metrics) (packageSet, error) {
	start := time.Now()
	order, err := packageOrder(ctx, e.goPath, p.Root, p.Tags, stats)
	if err != nil {
		return nil, err
	}
	if len(order) == 0 {
		return nil, errors.New("empty package graph")
	}
	stats.elapsed("discovery", start)
	builder := keyBuilder{root: p.Root, stats: stats, configs: make(map[string]string),
		toolchain: e.buildKey, tags: p.Tags}
	if !e.reuse {
		builder.namespace = p.Checkout
	}
	batch := packageBatch{token.NewFileSet(), make(map[string]*types.Package), make(map[string]*artifact), stats, e.layout}
	keys := make(map[string]string, len(order))
	set := make(packageSet, len(order))
	for _, input := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		version, err := builder.version(input, keys)
		if err != nil {
			return nil, err
		}
		key := version.key
		payload := e.artifacts[key]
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
			payload, err = batch.check(version)
			if err != nil {
				return nil, fmt.Errorf("check %s: %w", input.ImportPath, err)
			}
		} else {
			stats.Hits++
		}
		keys[input.ImportPath] = key
		batch.artifacts[input.ImportPath] = payload
		set[input.ImportPath] = binding{payload, !input.DepOnly}
	}
	return set, nil
}

func (e *engine) addMetrics(stats metrics) {
	e.builds++
	e.totals.MetadataJobs += stats.MetadataJobs
	e.totals.LogicalBytesRead += stats.LogicalBytesRead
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

func (e *engine) find(p params) (*snapshot, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	live := e.checkouts[p.Checkout]
	if live == nil || !p.Historical && live.current != p.Generation {
		return nil, errStaleGeneration
	}
	snapshot := live.versions[p.Generation]
	if snapshot == nil {
		return nil, errStaleGeneration
	}
	return snapshot, nil
}

func (e *engine) query(p params, references bool) (any, error) {
	snapshot, err := e.find(p)
	if err != nil {
		return nil, err
	}
	if !filepath.IsLocal(p.File) || filepath.ToSlash(filepath.Clean(p.File)) != p.File || p.Offset < 0 {
		return nil, errors.New("invalid query source")
	}
	var selected occurrence
	var found bool
	snapshot.each(func(pkg binding) bool {
		if pkg.workspace && pkg.artifact.facts != nil {
			selected, found = pkg.artifact.facts.lookup(p.File, p.Offset)
		}
		return !found
	})
	if !found || !selected.supported {
		return nil, errors.New("unsupported query target")
	}
	var matches []span
	var def *span
	mapped := false
	snapshot.each(func(pkg binding) bool {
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
	if mapped {
		return nil, errors.New("source-mapped symbol is outside indexed scope")
	}
	if def == nil {
		return nil, errors.New("definition is outside indexed scope")
	}
	if !references || p.IncludeDeclaration {
		matches = append(matches, *def)
	}
	slices.SortFunc(matches, func(a, b span) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.StartLine, b.StartLine),
			cmp.Compare(a.StartColumn, b.StartColumn), cmp.Compare(a.EndLine, b.EndLine),
			cmp.Compare(a.EndColumn, b.EndColumn))
	})
	locations := make([][]any, 0, len(matches))
	for _, location := range slices.Compact(matches) {
		locations = append(locations, location.asSlice())
	}
	return map[string]any{"checkout": snapshot.checkout, "generation": snapshot.number, "tags": snapshot.tags,
		"coverage": "complete", "locations": locations, "historical": p.Historical}, nil
}

// dropUnusedBase runs under the engine locks. Queries use an immutable
// snapshot, so publish replacement views and leave existing readers alone.
func (e *engine) dropUnusedBase() {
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

func (e *engine) release(p params) error {
	e.buildMu.Lock()
	defer e.buildMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	live := e.checkouts[p.Checkout]
	if live == nil || live.versions[p.Generation] == nil {
		return errStaleGeneration
	}
	delete(live.versions, p.Generation)
	if live.current == p.Generation {
		live.current = 0
	}
	if len(live.versions) == 0 {
		delete(e.checkouts, p.Checkout)
	}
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
	return nil
}

func (e *engine) stats() any {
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
		"generations": generations, "basePackages": len(e.base), "deltaEntries": deltas,
		"snapshotMetadataEstimateBytes": snapshotMetadata, "maxCheckoutMetadataEstimateBytes": maxCheckoutMetadata,
		"sharedBaseMetadataEstimateBytes": sharedBaseMetadata,
		"liveUniquePayloads":              len(liveKeys), "unreferencedBasePayloads": unreferencedBase,
		"unreferencedBaseExportBytes": unreferencedBaseExports,
		"referencedPayloads":          referenced, "uniquePayloads": len(e.artifacts), "exportPayloadBytes": payloadBytes,
		"postingsBytes": postings, "occurrences": occurrences, "declarations": declarations, "references": refs,
		"heapAllocBytes": memory.HeapAlloc, "heapInuseBytes": memory.HeapInuse,
		"totalAllocBytes": memory.TotalAlloc}
}
