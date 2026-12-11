package semanticindex

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/tools/go/types/objectpath"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

type dependencyFile struct {
	name   string
	digest [sha256.Size]byte
	size   int64
}

// dependencySource belongs to an artifact keyed by the full selected source
// and dependency graph.
type dependencySource struct {
	dir       string
	module    *module
	importMap map[string]string
	files     []dependencyFile
}

// Bound both declaration records and negative memos. Entries contain only
// strings and coordinates, so eviction cannot keep an artifact live.
const (
	maxDependencyMemoBytes   = 2 << 20
	maxDependencyMemoEntries = 128
)

type dependencyMemo struct {
	declarations map[string]Span
	bytes        int
}

type dependencyNavigator struct {
	// A cold declaration check uses its caller's budget and runs independently
	// of publication. Warm requests do not acquire this slot.
	coldSlot chan struct{}
	sizes    types.Sizes
	maxBytes int64

	mu           sync.RWMutex
	entries      map[string]dependencyMemo
	order        []string
	bytes, spans int
}

func (n *dependencyNavigator) cached(key string) (dependencyMemo, bool) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	memo, ok := n.entries[key]
	return memo, ok
}

// cache accounts conservatively for table storage and owned strings. A single
// larger declaration set can still answer its caller without being retained.
func (n *dependencyNavigator) cache(key string, declarations map[string]Span) {
	bytes := 64 + len(key)
	for symbol, span := range declarations {
		bytes += 96 + len(symbol) + len(span.File)
	}
	if bytes > maxDependencyMemoBytes {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, cached := n.entries[key]; cached {
		return
	}
	for len(n.order) >= maxDependencyMemoEntries || n.bytes+bytes > maxDependencyMemoBytes {
		n.evictOldest()
	}
	if n.entries == nil {
		n.entries = make(map[string]dependencyMemo)
	}
	n.entries[key] = dependencyMemo{declarations: declarations, bytes: bytes}
	n.order = append(n.order, key)
	n.bytes += bytes
	n.spans += len(declarations)
}

// evictOldest requires the cache lock.
func (n *dependencyNavigator) evictOldest() {
	key := n.order[0]
	old := n.entries[key]
	delete(n.entries, key)
	n.order[0] = ""
	n.order = n.order[1:]
	n.bytes -= old.bytes
	n.spans -= len(old.declarations)
}

func (n *dependencyNavigator) ownership() (entries, spans, bytes int) {
	if n == nil {
		return 0, 0, 0
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return len(n.entries), n.spans, n.bytes
}

func (b *keyBuilder) dependencySource(pkg packageInput) *dependencySource {
	if !pkg.DepOnly || len(pkg.GoFiles) == 0 || watch.Within(b.root, pkg.Dir) ||
		b.vendorRoot != "" && watch.Within(b.vendorRoot, pkg.Dir) {
		return nil
	}
	files := make([]dependencyFile, 0, len(pkg.GoFiles))
	for _, name := range pkg.GoFiles {
		absolute := filepath.Join(pkg.Dir, name)
		entry, ok := b.inputScope(absolute)[absolute]
		if !ok || !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || filepath.Base(name) != name {
			return nil
		}
		files = append(files, dependencyFile{name: name, digest: entry.Digest, size: entry.Size})
	}
	var language *module
	if pkg.Module != nil {
		language = &module{GoVersion: pkg.Module.GoVersion}
	}
	return &dependencySource{dir: pkg.Dir, module: language, importMap: pkg.ImportMap, files: files}
}

// read verifies only the selected inputs of a requested package. No discovery
// or external inventory scan is needed to recover declarations. A linked file
// is read under links, the options of the inventory that covers the package.
func (d *dependencySource) read(ctx context.Context, path string, links watch.Options, remaining *int64) (_ packageVersion, resultErr error) {
	if err := ctx.Err(); err != nil {
		return packageVersion{}, err
	}
	root, err := safefs.OpenRoot(d.dir)
	if err != nil {
		return packageVersion{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	version := packageVersion{input: packageInput{
		ImportPath: path, Dir: d.dir, DepOnly: true, ImportMap: d.importMap, Module: d.module,
	}}
	for _, file := range d.files {
		if file.size < 0 || file.size > *remaining {
			return packageVersion{}, ErrInputBudget
		}
		data, _, err := safefs.ReadFile(ctx, root, file.name, file.size)
		if errors.Is(err, safefs.ErrNotRegular) && links.LinkRoot != "" {
			data, err = watch.ReadLinkedInput(ctx, links, filepath.Join(d.dir, file.name), file.size)
		}
		if err != nil {
			return packageVersion{}, err
		}
		if sha256.Sum256(data) != file.digest {
			return packageVersion{}, ErrInputsChanged
		}
		*remaining -= int64(len(data))
		version.sources = append(version.sources, source{
			name: "external:" + filepath.ToSlash(filepath.Join(d.dir, file.name)), data: data,
		})
	}
	return version, nil
}

func dependencySymbol(symbol string) bool {
	_, tail, ok := strings.Cut(symbol, "\x00")
	return ok && (strings.HasPrefix(tail, "package\x00") || strings.HasPrefix(tail, "object\x00"))
}

func (s *snapshot) dependencyDefinition(ctx context.Context, symbol string) (Span, bool, error) {
	if s.dependencyNavigation == nil || !dependencySymbol(symbol) {
		return Span{}, false, nil
	}
	path, _, _ := strings.Cut(symbol, "\x00")
	pkg, changed := s.delta[path]
	if !changed {
		pkg = s.base[path]
	}
	if pkg.artifact == nil || pkg.workspace || pkg.canonicalPath(path) != path || pkg.artifact.dependency == nil {
		return Span{}, false, nil
	}
	navigation := s.dependencyNavigation
	key := pkg.artifact.key
	if memo, ok := navigation.cached(key); ok {
		return memo.find(symbol, ctx.Err())
	}
	select {
	case navigation.coldSlot <- struct{}{}:
		defer func() { <-navigation.coldSlot }()
	case <-ctx.Done():
		return Span{}, false, ctx.Err()
	}
	if memo, ok := navigation.cached(key); ok {
		return memo.find(symbol, ctx.Err())
	}
	locations, stableFailure, err := s.loadDependencyDeclarations(ctx, path, pkg.artifact.dependency)
	if err == nil || stableFailure && ctx.Err() == nil {
		navigation.cache(key, locations)
	}
	return (dependencyMemo{declarations: locations}).find(symbol, ctx.Err())
}

func (m dependencyMemo) find(symbol string, err error) (Span, bool, error) {
	if err != nil {
		return Span{}, false, err
	}
	if m.declarations == nil {
		return Span{}, false, fmt.Errorf("%w: dependency declaration source could not be verified", ErrUnsupported)
	}
	loc, ok := m.declarations[symbol]
	return loc, ok, nil
}

// linkOptions returns the link rules of the inventory that covers dir. An
// artifact can be shared by several checkouts, so it does not hold them itself.
func (s *snapshot) linkOptions(dir string) watch.Options {
	if s.selection.observes(s.root, dir) {
		return s.checkoutLinks
	}
	if s.external == nil {
		return watch.Options{}
	}
	return s.external.options
}

func (s *snapshot) loadDependencyDeclarations(ctx context.Context, path string, dependency *dependencySource) (map[string]Span, bool, error) {
	remaining := s.dependencyNavigation.maxBytes
	version, err := dependency.read(ctx, path, s.linkOptions(dependency.dir), &remaining)
	if err != nil {
		return nil, errors.Is(err, ErrInputBudget), err
	}
	batch := packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), packagePaths: make(map[string]string),
		stats: &Work{StageNanos: make(map[string]int64)}, sizes: s.dependencyNavigation.sizes,
		declarationsOnly: true, readDependency: func(artifact *artifact, path string) (packageVersion, error) {
			if artifact.dependency == nil {
				return packageVersion{}, ErrUnsupported
			}
			return artifact.dependency.read(ctx, path, s.linkOptions(artifact.dependency.dir), &remaining)
		}}
	if s.exports != nil {
		// Publication sealed these exports; nothing is listed here. An import
		// without one is checked from its verified source.
		batch.compilerExport = func(path string) (string, error) { return s.exports.path(ctx, batch.stats, path) }
	}
	s.eachPackage(func(name string, pkg binding) bool {
		batch.artifacts[name] = pkg.artifact
		batch.packagePaths[name] = pkg.canonicalPath(name)
		return ctx.Err() == nil
	})
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	_, info, err := batch.checkTypes(version, nil)
	if err != nil {
		// Parser and checker failures on verified source are stable, provided
		// every import completed. An unavailable import can be transient.
		return nil, !batch.importFailed, err
	}
	data := make(map[string][]byte, len(version.sources))
	for _, src := range version.sources {
		data[src.name] = src.data
	}
	locations := make(map[string]Span)
	var encoder objectpath.Encoder
	for ident, obj := range info.Defs {
		if obj != nil && obj.Exported() && supported(obj) {
			key := symbolWithPackagePaths(batch.fset, &encoder, obj, batch.packagePaths)
			if dependencySymbol(key) {
				start, end := batch.fset.PositionFor(ident.Pos(), false), batch.fset.PositionFor(ident.End(), false)
				locations[key] = physicalSpan(start, end, data[start.Filename])
			}
		}
	}
	return locations, false, nil
}
