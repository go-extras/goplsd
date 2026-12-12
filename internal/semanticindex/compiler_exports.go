package semanticindex

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// deferExports reports whether discovery of p leaves compiler export
// resolution to the build.
//
// For exports, go list checks the build cache for the whole graph, which is
// most of its time. The external inventory precedes the authoritative
// listing. A checker importing a dependency outside the workspace
// waits for that listing, while other build work can proceed.
// This applies to the first discovery of a checkout, which
// lists the whole graph. Later ones follow a change, and requests without a
// checkout inventory confirm the graph with a second list, which would then
// be a third.
func (e *Engine) deferExports(p publishRequest, prior *snapshot) bool {
	return prior == nil && p.inputs != nil && p.goHeaders && e.maxFiles > 0
}

// dryRunsExports reports whether the deferred listing of p first tries a dry
// run, which needs no separate query of the build cache.
func (e *Engine) dryRunsExports(p publishRequest) bool {
	return e.persister == nil && !e.tests && p.selection.File == "" && p.selection.VendorRoot == "" && !p.selection.filtered()
}

// cacheQuery asks Go which dependencies of a deferred discovery have compiler
// exports in the build cache, while the external inventory is taken. A checker
// then waits for the authoritative listing only for those. The others are
// checked from observed source, which is correct whatever the cache holds by
// then, so an answer that becomes outdated costs time but not correctness.
type cacheQuery struct {
	cancel  context.CancelFunc
	done    chan struct{}
	stats   Work
	targets map[string][]int
	inCache map[string]bool
	err     error
}

// queryCache reads order until the query is done. The caller must not change
// it before take or stop returns.
func (e *Engine) queryCache(ctx context.Context, p publishRequest, order []packageInput) *cacheQuery {
	ctx, cancel := context.WithCancel(ctx)
	query := &cacheQuery{cancel: cancel, done: make(chan struct{}), stats: Work{StageNanos: make(map[string]int64)},
		targets: compilerExportTargets(func(path string) bool { return p.selection.observes(p.Root, path) }, order)}
	go func() {
		defer close(query.done)
		flags, environment, cleanup, err := listingFlags(ctx, e.environment, p.Tags, p.selection)
		if err != nil {
			query.err = err
			return
		}
		listing := exportFileListing{goPath: e.goPath, root: p.Root, environment: environment, flags: flags, maxBytes: e.maxBytes, stats: &query.stats}
		query.inCache, query.err = listing.fresh(ctx, order, query.targets)
		query.err = errors.Join(query.err, cleanup())
	}()
	return query
}

// take marks the dependencies in order that the build cache does not hold for
// a check from source, and returns what the cache holds. It returns nil and
// leaves every dependency pending if the query failed; the authoritative
// listing then asks again and reports the failure.
func (q *cacheQuery) take(order []packageInput, stats *Work) map[string]bool {
	if q == nil {
		return nil
	}
	start := time.Now()
	<-q.done
	stats.elapsed("build-cache-wait", start)
	for stage, nanos := range q.stats.StageNanos {
		stats.StageNanos[stage] += nanos
	}
	if q.err != nil {
		return nil
	}
	cached := cachedTargets(order, q.targets, q.inCache)
	for path, indexes := range q.targets {
		if _, ok := cached[path]; ok {
			continue
		}
		for _, i := range indexes {
			order[i].ExportPending = false
		}
	}
	return q.inCache
}

// stop ends a query nobody took, and waits for its go list to exit.
func (q *cacheQuery) stop() {
	if q != nil {
		q.cancel()
		<-q.done
	}
}

// exportListing owns the authoritative graph and export listing started
// after the first external observation.
type exportListing struct {
	cancel context.CancelFunc
	done   chan struct{}
	stats  Work
	order  []packageInput
	err    error
}

// listExports starts that listing. inCache is the answer of a cacheQuery, or nil.
func (e *Engine) listExports(ctx context.Context, p publishRequest, witness *externalWitness, inputs watch.Snapshot, bootstrap []packageInput,
	inCache map[string]bool,
) *exportListing {
	ctx, cancel := context.WithCancel(ctx)
	listing := &exportListing{cancel: cancel, done: make(chan struct{}), stats: Work{StageNanos: make(map[string]int64)}}
	go func() {
		defer close(listing.done)
		if e.dryRunsExports(p) {
			archives, err := e.confirmDryExports(ctx, p, bootstrap, &listing.stats)
			if err == nil {
				listing.order = archives
				listing.err = verifyObservedExports(ctx, &listing.stats, witness, inputs)
				return
			}
			if ctx.Err() != nil {
				listing.err = ctx.Err()
				return
			}
		}
		listing.order, listing.err = e.listObservedExports(ctx, p, &listing.stats, witness, inputs, inCache)
	}()
	return listing
}

// confirmDryExports starts two listings after the external inventory. The
// narrow dry-run can use the initial targets only if the new full graph
// confirms them. The caller still verifies the inputs before using exports.
func (e *Engine) confirmDryExports(ctx context.Context, p publishRequest, bootstrap []packageInput, stats *Work) ([]packageInput, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		order []packageInput
		work  Work
		err   error
	}
	exports := make(chan result, 1)
	go func() {
		dry := result{order: slices.Clone(bootstrap), work: Work{StageNanos: make(map[string]int64)}}
		listing := exportFileListing{goPath: e.goPath, root: p.Root, environment: e.environment,
			flags: []string{"-pgo=off", "-tags=" + strings.Join(p.Tags, ",")}, maxBytes: e.maxBytes,
			stats: &dry.work, canonical: func(path string) string { return path }}
		dry.err = listing.dryRun(ctx, dry.order, compilerExportTargets(func(path string) bool { return p.selection.observes(p.Root, path) }, dry.order))
		if dry.err != nil {
			// A failed dry run makes this confirmation unusable. Stop the
			// competing graph command so the fallback can use the time left.
			cancel()
		}
		exports <- dry
	}()
	order, err := packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, false, e.maxBytes, stats, p.selection, p.inputs, false, nil)
	if err == nil && !sameGraph(bootstrap, order) {
		err = ErrInputsChanged
	}
	if err != nil {
		cancel()
	}
	wait := time.Now()
	dry := <-exports
	stats.elapsed("metadata-load", wait)
	for stage, nanos := range dry.work.StageNanos {
		stats.StageNanos[stage] += nanos
	}
	if err != nil {
		return nil, err
	}
	if dry.err != nil {
		return nil, dry.err
	}
	stats.ExportsUncached += dry.work.ExportsUncached
	return dry.order, nil
}

// listObservedExports runs the authoritative graph and export commands after
// the external inventory, then verifies that same scope before returning
// any compiler export paths to a checker or a published snapshot.
func (e *Engine) listObservedExports(ctx context.Context, p publishRequest, stats *Work, witness *externalWitness, inputs watch.Snapshot,
	inCache map[string]bool,
) ([]packageInput, error) {
	order, err := packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.tests, e.maxBytes,
		stats, p.selection, p.inputs, true, inCache)
	if err != nil {
		return nil, err
	}
	if err := verifyObservedExports(ctx, stats, witness, inputs); err != nil {
		return nil, err
	}
	return order, nil
}

func verifyObservedExports(ctx context.Context, stats *Work, witness *externalWitness, inputs watch.Snapshot) error {
	if witness == nil {
		return ctx.Err()
	}
	start := time.Now()
	current, err := watch.ScanReuse(ctx, witness.options, inputs)
	stats.elapsed("export-input-proof", start)
	if err != nil {
		return err
	}
	if current.Revision != witness.revision {
		return ErrInputsChanged
	}
	return nil
}

// stop ends a listing nobody took, and waits for its go list to exit.
func (l *exportListing) stop() {
	if l != nil {
		l.cancel()
		<-l.done
	}
}

// compilerExportList finds the compiler exports of dependencies outside the
// workspace whose artifacts came from a discovery that deferred them.
//
// For a deferred discovery, the exports come from the listing started with
// it, which must name the same packages, files, imports, and errors, or the
// build fails with ErrInputsChanged. A build takes them when a checker first
// needs one, and otherwise before publication, which then retains the listed
// order: a published snapshot holds only exports its own listing verified. A
// later build has the exports in its own order, while its artifacts may still
// be the deferred ones.
type compilerExportList struct {
	mu sync.Mutex
	// listing is the deferred discovery's listing until it is taken.
	listing *exportListing
	// order is the order the listing must match, or that carries the
	// exports, until they are resolved.
	order []packageInput
	paths map[string]string
	// err records a listing that failed or named another graph.
	err error
	// complete is the listed order, until publication takes it.
	complete []packageInput
}

// newCompilerExportList returns nil when order names no compiler export and no
// listing has to confirm it.
func newCompilerExportList(order []packageInput, listing *exportListing) *compilerExportList {
	if listing != nil || pendingExports(order) {
		return &compilerExportList{order: order, listing: listing}
	}
	if slices.ContainsFunc(order, func(input packageInput) bool { return input.Export != "" }) {
		return &compilerExportList{order: order}
	}
	return nil
}

func (l *compilerExportList) path(ctx context.Context, stats *Work, importPath string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.resolve(ctx, stats); err != nil {
		return "", err
	}
	return l.paths[importPath], nil
}

// resolve requires l.mu.
func (l *compilerExportList) resolve(ctx context.Context, stats *Work) error {
	if l.paths != nil || l.err != nil {
		return l.err
	}
	if l.listing == nil {
		l.paths, l.order = exportPaths(l.order), nil
		return nil
	}
	start := time.Now()
	select {
	case <-l.listing.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	stats.elapsed("compiler-export-wait", start)
	listing := l.listing
	l.listing = nil
	// The listing kept its own counters while discovery ran beside it.
	stats.MetadataJobs += listing.stats.MetadataJobs
	stats.ExportsUncached += listing.stats.ExportsUncached
	stats.StageNanos["compiler-export-list"] += listing.stats.StageNanos["metadata-load"]
	switch {
	case listing.err != nil:
		l.err = listing.err
	case !sameGraph(l.order, listing.order):
		l.err = ErrInputsChanged
	default:
		stats.ExportsListed++
		l.paths, l.complete, l.order = exportPaths(listing.order), listing.order, nil
	}
	return l.err
}

// settle takes a listing that no checker needed, and returns the listed
// order for publication to retain, or the listing's failure.
func (l *compilerExportList) settle(ctx context.Context, stats *Work) ([]packageInput, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listing != nil || l.err != nil {
		if err := l.resolve(ctx, stats); err != nil {
			return nil, err
		}
	}
	complete := l.complete
	l.complete = nil
	return complete, nil
}

// seal resolves the exports a published snapshot keeps for dependency
// navigation, after settle, so it retains no order.
func (l *compilerExportList) seal() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.paths == nil && l.listing == nil && l.err == nil {
		l.paths, l.order = exportPaths(l.order), nil
	}
}

func exportPaths(order []packageInput) map[string]string {
	paths := make(map[string]string, len(order))
	for _, input := range order {
		if input.Export != "" {
			paths[input.ImportPath] = input.Export
		}
	}
	return paths
}

// deferredArtifacts reports whether set holds an artifact whose export only
// a compilerExportList can find.
func deferredArtifacts(set packageSet) bool {
	for _, pkg := range set {
		if pkg.artifact != nil && pkg.artifact.exportPending {
			return true
		}
	}
	return false
}

func pendingExports(order []packageInput) bool {
	for _, input := range order {
		if input.ExportPending {
			return true
		}
	}
	return false
}

// sameGraph reports whether two lists of one checkout name the same
// packages, files, imports, and modules in the same order, whatever
// exports they carry.
func sameGraph(left, right []packageInput) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := left[i], right[i]
		a.Export, a.ExportPending = "", false
		b.Export, b.ExportPending = "", false
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}

// retainCompleteOrder replaces the deferred order of discovery with the
// listed one, so the next discovery and every reuse of the metadata compare
// against the graph that a discovery listing exports would have published.
func retainCompleteOrder(discovery *discoveredInputs, complete []packageInput, stats *Work) error {
	discovery.order = complete
	if discovery.graph != ([32]byte{}) {
		start := time.Now()
		graph, err := graphDigest(complete)
		stats.elapsed("metadata-fingerprint", start)
		if err != nil {
			return err
		}
		discovery.graph = graph
	}
	if len(discovery.metadata) != 0 {
		start := time.Now()
		metadata, err := retainMetadata(complete)
		stats.elapsed("retain-metadata", start)
		if err != nil {
			metadata = nil
		}
		discovery.metadata = metadata
	}
	return nil
}
