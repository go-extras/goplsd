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
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// A first discovery after a restart waits for go list, and the external
// inventory then waits for its graph. When the persister holds the graph
// that the previous lifetime listed for the same checkout and profile, the
// inventory uses the stored scope before running the authoritative listing.
// The stored graph is a guess: discovery keeps the inventory only if the
// listing confirms its scope, packages, files, and errors. Export paths may
// change inside the confirmed scope. Input observations bracket the listing.
//
// Until go list agrees, the inventory should read only where the current
// checkout can select packages, so a stored graph that names a directory or
// module file elsewhere, stale or damaged, is not used. This is a check for
// stale paths when the discovery starts, not an access guarantee: a link
// that changes before the inventory pins its roots is read where it then
// points. The store is private to its user, and publication still requires
// go list to return exactly the stored graph.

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
	data, restart := splitStoredGraphDigests(e.persister.loadGraph(ctx, key))
	var stored []packageInput
	if data != nil {
		stored, err = decodeStoredGraph(data, e.maxBytes)
	}
	stats.elapsed("stored-graph-load", start)
	if data == nil || err != nil {
		return discoveredInputs{}, false, nil
	}

	// The scope reads the current go.mod and go.work files, which the
	// inventory reads again, and the inventory reads only checkout files
	// that the graph does not select, so what both mark checked holds for
	// any graph; only their reads must not count twice against the input
	// budget.
	spent := builder.inputBytes
	start = time.Now()
	roots, scoped := e.graphScope(builder)
	builder.inputBytes = spent
	scoped = scoped && withinGraphScope(p.Root, roots, stored)
	stats.elapsed("stored-graph-scope", start)
	guessed, guessErr := discoveredInputs{}, errStoredGraphScope
	if scoped {
		guessed, guessErr = e.inventory(ctx, p, builder, stored, data, &restart)
	}
	if guessErr != nil {
		guessed.external.close()
		if scoped {
			stats.StoredGraphMisses++
		}
		builder.inputBytes = spent
		return discoveredInputs{}, false, nil
	}
	start = time.Now()
	order, err := e.confirmStoredGraph(ctx, p, stats, guessed)
	stats.elapsed("stored-graph-confirm", start)
	if err != nil {
		guessed.external.close()
		return discoveredInputs{}, true, err
	}
	if reflect.DeepEqual(stored, order) {
		stats.StoredGraphs++
		guessed.storedGraph = guessed.external == nil || guessed.external.restartScope == ([sha256.Size]byte{}) ||
			guessed.external.restartScope == restart.scope
		return guessed, true, nil
	}
	stats.StoredGraphMisses++
	if sameGraph(stored, order) {
		if err := retainCompleteOrder(&guessed, order, stats); err != nil {
			guessed.external.close()
			return discoveredInputs{}, true, err
		}
		return guessed, true, nil
	}
	guessed.external.close()
	builder.inputBytes = spent
	return discoveredInputs{}, false, nil
}

// confirmStoredGraph preserves the source inputs of a graph built without
// compiler exports. Fresh package selection and the external input proof are
// still required. The build rekeys each artifact from the observed sources.
func (e *Engine) confirmStoredGraph(ctx context.Context, p publishRequest, stats *Work, guessed discoveredInputs) ([]packageInput, error) {
	if slices.ContainsFunc(guessed.order, func(pkg packageInput) bool { return pkg.Export != "" || pkg.ExportPending }) {
		return e.listObservedExports(ctx, p, stats, guessed.external, guessed.inputs, nil)
	}
	order, err := packageOrder(ctx, e.goPath, p.Root, e.environment, p.Tags, e.tests, e.maxBytes,
		stats, p.selection, p.inputs, false, nil)
	if err != nil {
		return nil, err
	}
	if err := verifyObservedExports(ctx, stats, guessed.external, guessed.inputs); err != nil {
		return nil, err
	}
	if sameGraph(guessed.order, order) {
		return guessed.order, nil
	}
	return order, nil
}

// graphScope returns the directories outside the checkout where a stored
// graph may name packages and module files: the toolchain and module cache
// that the environment names, the current workspace modules, and the local
// replacements that the current go.mod and go.work files declare. ok is
// false when those files cannot be read as the inventory would read them.
func (e *Engine) graphScope(b *keyBuilder) (roots []string, ok bool) {
	var goroot, cache string
	for _, entry := range e.environment {
		if value, found := strings.CutPrefix(entry, "GOROOT="); found {
			goroot = value
		} else if value, found := strings.CutPrefix(entry, "GOMODCACHE="); found {
			cache = value
		}
	}
	for _, root := range []string{goroot, cache} {
		if filepath.IsAbs(root) {
			roots = append(roots, filepath.Clean(root))
		}
	}
	roots = append(roots, b.moduleRoots...)
	if b.workspace == nil || b.vendorRoot != "" {
		return roots, true
	}
	// Without a cache, the locations are the local replacements only.
	locations, err := moduleLocations(b, "")
	if err != nil {
		return nil, false
	}
	for _, sources := range locations {
		for _, source := range sources {
			roots = append(roots, source.root)
		}
	}
	return roots, true
}

// withinGraphScope reports whether every directory and module file that the
// inventory of order reads outside root lies within root or one of roots
// once symbolic links are resolved now, as the inventory resolves them when
// it pins its roots. A path that does not resolve is outside.
func withinGraphScope(root string, roots []string, order []packageInput) bool {
	resolved := make(physicalPaths)
	var physicalRoots []string
	for _, scope := range append([]string{root}, roots...) {
		if physical, ok := resolved.resolve(scope); ok {
			physicalRoots = append(physicalRoots, physical)
		}
	}
	inside := func(path string) bool {
		if watch.Within(root, path) {
			return true
		}
		physical, ok := resolved.resolve(path)
		return ok && slices.ContainsFunc(physicalRoots, func(scope string) bool { return watch.Within(scope, physical) })
	}
	for _, pkg := range order {
		if !inside(pkg.Dir) {
			return false
		}
		for module := pkg.Module; module != nil; module = module.Replace {
			if module.GoMod != "" && !inside(module.GoMod) {
				return false
			}
		}
	}
	return true
}

// physicalPaths resolves absolute paths through symbolic links. It resolves
// each directory once, so the paths of a package graph cost about one Lstat
// per distinct directory. A path that does not resolve maps to "".
type physicalPaths map[string]string

func (r physicalPaths) resolve(path string) (string, bool) {
	if physical, ok := r[path]; ok {
		return physical, physical != ""
	}
	var physical string
	if parent := filepath.Dir(path); parent == path {
		physical = path
	} else if base, ok := r.resolve(parent); ok {
		info, err := os.Lstat(path)
		switch {
		case err != nil:
		case info.Mode()&fs.ModeSymlink != 0:
			if target, err := filepath.EvalSymlinks(path); err == nil {
				physical = target
			}
		default:
			physical = filepath.Join(base, filepath.Base(path))
		}
	}
	r[path] = physical
	return physical, physical != ""
}

var (
	errStoredGraph      = errors.New("stored package graph is malformed")
	errStoredGraphScope = errors.New("stored package graph names paths outside the current modules")
)

// maxStoredGraphJSON bounds a decoded stored graph when the engine has no
// smaller limit for go list output.
const maxStoredGraphJSON = 64 << 20

// decodeStoredGraph decodes a graph from the store, which the external
// inventory reads before go list confirms it. It is bounded like the go list
// output it stands for, and every path it names is absolute and clean, or a
// local file name within a package directory.
func decodeStoredGraph(data []byte, maxBytes int64) ([]packageInput, error) {
	data, _ = splitStoredGraphDigests(data)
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

// cleanAbsolute checks a path's form on its native spelling. go list reports
// an absolute replacement as go.mod spells it, which on Windows can use
// forward slashes; the graph keeps that spelling for its comparison.
func cleanAbsolute(path string, optional bool) bool {
	if path == "" {
		return optional
	}
	native := filepath.FromSlash(path)
	return filepath.IsAbs(native) && filepath.Clean(native) == native
}

// inventory finishes a first discovery of p from order, as discover does
// after go list: the graph and metadata digests, the external inventory,
// and the workspace metadata. metadata is order's retained form, if known.
func (e *Engine) inventory(ctx context.Context, p publishRequest, builder *keyBuilder, order []packageInput, metadata []byte, restart *storedExternalDigests) (discoveredInputs, error) {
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
	discovery.external, discovery.inputs, err = externalInputs(ctx, builder.observes, p.selection, order, e.maxFiles, e.maxBytes,
		p.goHeaders, modules, len(discovery.metadata) != 0, &e.externalProofs, restart)
	if discovery.inputs.ReusedBytes > 0 {
		stats.elapsed("stored-external-digest-proof", start)
	}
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
		e.persister.saveGraph(key, recordStoredGraphDigests(discovery.metadata, discovery.external))
	}
}
