package semanticindex

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"
)

// deferExports reports whether discovery of p lists its package graph
// without compiler exports while another go list finds them.
//
// For exports, go list checks the build cache for the whole graph, which is
// most of its time. Without exports it returns sooner, so the external
// inventory and store restores start while the exports are still being
// listed; only a checker importing a dependency outside the workspace has to
// wait for them. This applies to the first discovery of a checkout, which
// lists the whole graph. Later ones follow a change, and requests without a
// checkout inventory confirm the graph with a second list, which would then
// be a third. A filtered workspace lists with -e, where a package can lack
// an export without failing the list; it is not deferred, so a deferred
// dependency always has one.
func (e *Engine) deferExports(p publishRequest, prior *snapshot) bool {
	filtered := p.selection.FilterDirectories || len(p.selection.ExcludedRoots) != 0
	return prior == nil && p.inputs != nil && p.goHeaders && e.maxFiles > 0 && !filtered
}

// exportListing is a go list of the graph with exports, started with the
// discovery that defers them.
type exportListing struct {
	cancel context.CancelFunc
	done   chan struct{}
	stats  Work
	order  []packageInput
	err    error
}

func (e *Engine) listExports(ctx context.Context, p publishRequest) *exportListing {
	ctx, cancel := context.WithCancel(ctx)
	listing := &exportListing{cancel: cancel, done: make(chan struct{}), stats: Work{StageNanos: make(map[string]int64)}}
	go func() {
		defer close(listing.done)
		listing.order, listing.err = packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.tests, e.maxBytes,
			&listing.stats, p.selection, p.inputs, true)
	}()
	return listing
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
// For a deferred discovery, it takes them from the listing started with the
// discovery, or lists the graph again in the same way, and fails with
// ErrInputsChanged unless both lists name the same packages and files. A
// build takes them before publication validates its inputs again, as with a
// single list. A later build of the same graph has the exports in its own
// order, and its artifacts may still be the deferred ones.
type compilerExportList struct {
	mu        sync.Mutex
	listing   *exportListing
	list      func(context.Context, *Work) ([]packageInput, error)
	fromOrder bool
	order     []packageInput
	paths     map[string]string
	// complete is the listed order, until publication takes it.
	complete []packageInput
}

// newCompilerExportList returns nil when order names no compiler export. It
// starts from the exports prior listed for the same graph of the same root,
// so a build that reuses the metadata of the last one does not list them
// again.
func (e *Engine) newCompilerExportList(p publishRequest, discovery discoveredInputs, prior *snapshot, listing *exportListing) *compilerExportList {
	if !pendingExports(discovery.order) {
		if !slices.ContainsFunc(discovery.order, func(input packageInput) bool { return input.Export != "" }) {
			return nil
		}
		return &compilerExportList{order: discovery.order, fromOrder: true}
	}
	list := &compilerExportList{order: discovery.order, listing: listing, list: func(ctx context.Context, stats *Work) ([]packageInput, error) {
		return packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.tests, e.maxBytes, stats, p.selection, p.inputs, true)
	}}
	if prior != nil && prior.exports != nil && prior.root == p.Root &&
		discovery.graph != ([32]byte{}) && discovery.graph == prior.graph {
		if paths := prior.exports.listed(); paths != nil {
			list.paths, list.order, list.list = paths, nil, nil
		}
	}
	return list
}

func (l *compilerExportList) path(ctx context.Context, stats *Work, importPath string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.paths == nil && l.fromOrder {
		l.keep(l.order)
		l.complete = nil
	}
	if l.paths == nil {
		var listed []packageInput
		var err error
		if l.listing != nil {
			listed, err = l.take(ctx, stats)
		} else {
			listed, err = l.list(ctx, stats)
		}
		if err != nil {
			return "", err
		}
		stats.ExportsListed++
		if !sameGraph(l.order, listed) {
			return "", ErrInputsChanged
		}
		l.keep(listed)
	}
	return l.paths[importPath], nil
}

// take waits for the listing started with the discovery.
func (l *compilerExportList) take(ctx context.Context, stats *Work) ([]packageInput, error) {
	start := time.Now()
	select {
	case <-l.listing.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	stats.elapsed("compiler-export-wait", start)
	listing := l.listing
	l.listing = nil
	stats.MetadataJobs += listing.stats.MetadataJobs
	stats.StageNanos["compiler-export-list"] += listing.stats.StageNanos["metadata-load"]
	return listing.order, listing.err
}

// settle waits for a listing the build did not need, and returns the
// complete order if the exports were listed. Publication retains that order,
// so its metadata and graph are those of a discovery that listed exports. A
// failed or different list is left for the next caller, which lists again.
func (l *compilerExportList) settle(ctx context.Context, stats *Work) []packageInput {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listing != nil {
		listed, err := l.take(ctx, stats)
		if err == nil && sameGraph(l.order, listed) {
			stats.ExportsListed++
			l.keep(listed)
		}
	}
	complete := l.complete
	l.complete = nil
	return complete
}

func (l *compilerExportList) keep(listed []packageInput) {
	paths := make(map[string]string, len(listed))
	for _, input := range listed {
		if input.Export != "" {
			paths[input.ImportPath] = input.Export
		}
	}
	l.paths, l.complete, l.order, l.list = paths, listed, nil, nil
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

// listed returns the exports listed so far, or nil. The map is never
// changed after it is stored.
func (l *compilerExportList) listed() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.paths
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
