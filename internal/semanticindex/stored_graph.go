package semanticindex

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"time"
)

// A first discovery after a restart waits for go list, and the external
// inventory then waits for its graph. When the persister holds the graph
// that the previous lifetime listed for the same checkout and profile, the
// inventory runs on that graph while go list runs beside it. The stored
// graph is only a guess: the discovery keeps the inventory only if go list
// returns exactly the stored graph, export paths, errors, and files
// included, and otherwise takes it again from the listed graph. Publication
// verifies the inputs afterwards, as for any discovery, and Go headers are
// checked against the inventoried bytes whatever the order of the two.

// storedGraphKey names the graph of p's checkout and profile in the store.
// It covers everything that selects go list's output besides the files.
func (e *Engine) storedGraphKey(p publishRequest) (string, error) {
	identity, err := json.Marshal(struct {
		Toolchain   string
		Environment []string
		Root        string
		Tags        []string
		Tests       bool
		Selection   Workspace
	}{e.buildKey, e.environment, p.Root, p.Tags, e.tests, p.selection})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(identity)
	return "package-graph:" + hex.EncodeToString(sum[:]), nil
}

// storesGraphs reports whether discoveries of p use and keep stored graphs:
// a checkout inventory with Go headers lets go list run once, and retained
// metadata gives the graph its stored form.
func (e *Engine) storesGraphs(p publishRequest) bool {
	return e.reuse && e.persister != nil && p.inputs != nil && p.goHeaders && !p.inputAliases && e.maxFiles > 0
}

// discoverFromStoredGraph runs the first discovery of p from its stored
// graph. ok is false when there is none, and the caller discovers as usual.
func (e *Engine) discoverFromStoredGraph(ctx context.Context, p publishRequest, builder *keyBuilder) (_ discoveredInputs, ok bool, _ error) {
	stats := builder.stats
	key, err := e.storedGraphKey(p)
	if err != nil {
		return discoveredInputs{}, false, nil
	}
	start := time.Now()
	data := e.persister.loadGraph(ctx, key)
	var stored []packageInput
	if data != nil {
		stored, err = decodeStoredGraph(data, e.maxBytes)
	}
	stats.elapsed("stored-graph-load", start)
	if data == nil || err != nil {
		return discoveredInputs{}, false, nil
	}

	listing := &graphListing{done: make(chan struct{}), stats: Work{StageNanos: make(map[string]int64)}}
	listCtx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(listing.done)
		listing.order, listing.err = packageOrder(listCtx, e.goPath, p.Root, e.environment, p.Tags, e.tests, e.maxBytes,
			&listing.stats, p.selection, p.inputs)
	}()
	// The inventory reads only checkout files that the graph does not
	// select, so what it marks checked holds for any graph; only its reads
	// must not count twice against the input budget.
	spent := builder.inputBytes
	guessed, guessErr := e.inventory(ctx, p, builder, stored, data)
	start = time.Now()
	select {
	case <-listing.done:
	case <-ctx.Done():
	}
	cancel()
	<-listing.done
	stats.elapsed("stored-graph-wait", start)
	// The list kept its own counters while the inventory ran beside it.
	stats.MetadataJobs += listing.stats.MetadataJobs
	for stage, elapsed := range listing.stats.StageNanos {
		stats.StageNanos[stage] += elapsed
	}
	if err := ctx.Err(); err != nil {
		guessed.external.close()
		return discoveredInputs{}, true, err
	}
	if listing.err != nil {
		guessed.external.close()
		return discoveredInputs{}, true, listing.err
	}
	if guessErr == nil && reflect.DeepEqual(stored, listing.order) {
		stats.StoredGraphs++
		guessed.storedGraph = true
		return guessed, true, nil
	}
	guessed.external.close()
	stats.StoredGraphMisses++
	builder.inputBytes = spent
	discovery, err := e.inventory(ctx, p, builder, listing.order, nil)
	return discovery, true, err
}

var errStoredGraph = errors.New("stored package graph is malformed")

// maxStoredGraphJSON bounds a decoded stored graph when the engine has no
// smaller limit for go list output.
const maxStoredGraphJSON = 64 << 20

// decodeStoredGraph decodes a graph from the store, which the external
// inventory reads before go list confirms it. It is bounded like the go list
// output it stands for, and every path it names is absolute and clean, or a
// local file name within a package directory.
func decodeStoredGraph(data []byte, maxBytes int64) ([]packageInput, error) {
	if len(data) > maxRetainedGraph {
		return nil, errStoredGraph
	}
	limit := int64(maxStoredGraphJSON)
	if maxBytes > 0 {
		limit = min(limit, maxBytes)
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	limited := &io.LimitedReader{R: reader, N: limit + 1}
	order, err := decodePackageOrder(limited)
	if err = errors.Join(err, reader.Close()); err != nil {
		return nil, err
	}
	if limited.N == 0 || len(order) == 0 {
		return nil, errStoredGraph
	}
	for _, pkg := range order {
		if pkg.ImportPath == "" || !cleanAbsolute(pkg.Dir, true) || !cleanAbsolute(pkg.Export, true) {
			return nil, errStoredGraph
		}
		for _, names := range [][]string{pkg.GoFiles, pkg.EmbedFiles, pkg.SFiles, pkg.SysoFiles} {
			if slices.ContainsFunc(names, func(name string) bool { return !filepath.IsLocal(name) }) {
				return nil, errStoredGraph
			}
		}
		for module := pkg.Module; module != nil; module = module.Replace {
			if !cleanAbsolute(module.Dir, true) || !cleanAbsolute(module.GoMod, true) {
				return nil, errStoredGraph
			}
		}
	}
	return order, nil
}

func cleanAbsolute(path string, optional bool) bool {
	if path == "" {
		return optional
	}
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

type graphListing struct {
	done  chan struct{}
	stats Work
	order []packageInput
	err   error
}

// inventory finishes a first discovery of p from order, as discover does
// after go list: the graph and metadata digests, the external inventory,
// and the workspace metadata. metadata is order's retained form, if known.
func (e *Engine) inventory(ctx context.Context, p publishRequest, builder *keyBuilder, order []packageInput, metadata []byte) (discoveredInputs, error) {
	stats := builder.stats
	if len(order) == 0 {
		return discoveredInputs{}, errors.New("empty package graph")
	}
	discovery := discoveredInputs{order: order}
	var err error
	start := time.Now()
	discovery.graph, err = graphDigest(order)
	stats.elapsed("metadata-fingerprint", start)
	if err != nil {
		return discoveredInputs{}, err
	}
	discovery.metadata = metadata
	if discovery.metadata == nil {
		start := time.Now()
		discovery.metadata, err = retainMetadata(order)
		stats.elapsed("retain-metadata", start)
		if err != nil {
			discovery.metadata = nil
		}
	}
	modules, err := externalModuleScope(builder, order, e.environment, e.maxFiles)
	if err != nil {
		return discoveredInputs{}, err
	}
	start = time.Now()
	discovery.external, discovery.inputs, err = externalInputs(ctx, p.Root, order, e.maxFiles, e.maxBytes,
		p.goHeaders, modules, len(discovery.metadata) != 0, &e.externalProofs)
	stats.elapsed("external-inventory", start)
	if err != nil {
		return discoveredInputs{}, err
	}
	if discovery.external == nil {
		return discovery, nil
	}
	start = time.Now()
	discovery.workspace, err = builder.workspaceMetadataDigest()
	stats.elapsed("metadata-fingerprint", start)
	if err != nil {
		discovery.external.close()
		return discoveredInputs{}, err
	}
	return discovery, nil
}

// keepGraph saves the graph of a discovery that the store does not hold
// yet, for the first discovery of the next lifetime.
func (e *Engine) keepGraph(p publishRequest, prior *snapshot, discovery discoveredInputs) {
	if !e.storesGraphs(p) || discovery.storedGraph || len(discovery.metadata) == 0 ||
		prior != nil && prior.root == p.Root && discovery.graph == prior.graph {
		return
	}
	if key, err := e.storedGraphKey(p); err == nil {
		e.persister.saveGraph(key, discovery.metadata)
	}
}
