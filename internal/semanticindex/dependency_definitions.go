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

// Bound declaration records, method facts and negative memos. Entries contain
// only strings, coordinates and method sets made of strings, so they cannot
// keep an artifact live.
const (
	maxDependencyMemoBytes   = 2 << 20
	maxDependencyMemoEntries = 128
)

type dependencyMemo struct {
	// declarations is nil when the package could not be checked.
	declarations map[string]Span
	// methods holds the facts of the exported methods that the package
	// declares. It is nil when they did not fit into the cache.
	methods map[string]methodFact
	bytes   int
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
// larger set can still answer its caller without being retained. When only
// the method facts are too large, the declarations are retained without them.
func (n *dependencyNavigator) cache(key string, memo dependencyMemo) {
	memo.bytes = 64 + len(key)
	for symbol, span := range memo.declarations {
		memo.bytes += 96 + len(symbol) + len(span.File)
	}
	if methods := dependencyMethodBytes(memo.methods); memo.bytes+methods <= maxDependencyMemoBytes {
		memo.bytes += methods
	} else {
		memo.methods = nil
	}
	if memo.bytes > maxDependencyMemoBytes {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, cached := n.entries[key]; cached {
		return
	}
	for len(n.order) >= maxDependencyMemoEntries || n.bytes+memo.bytes > maxDependencyMemoBytes {
		n.evictOldest()
	}
	if n.entries == nil {
		n.entries = make(map[string]dependencyMemo)
	}
	n.entries[key] = memo
	n.order = append(n.order, key)
	n.bytes += memo.bytes
	n.spans += len(memo.declarations)
}

// dependencyMethodBytes counts each descriptor and receiver once. A parsed
// fingerprint takes several times the length of its text.
func dependencyMethodBytes(methods map[string]methodFact) int {
	bytes := 0
	descriptors := make(map[*methodDescriptor]struct{})
	describe := func(descriptor *methodDescriptor) {
		if _, counted := descriptors[descriptor]; !counted {
			descriptors[descriptor] = struct{}{}
			bytes += 96 + len(descriptor.id) + 8*len(descriptor.fingerprint)
		}
	}
	receivers := make(map[*receiverMethodSet]struct{})
	for symbol, fact := range methods {
		bytes += 64 + len(symbol)
		describe(fact.descriptor)
		if _, counted := receivers[fact.receiver]; counted {
			continue
		}
		receivers[fact.receiver] = struct{}{}
		bytes += 64 + 8*len(fact.receiver.methods)
		for _, method := range fact.receiver.methods {
			describe(method)
		}
	}
	return bytes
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

// methodSymbol reports whether symbol names a method by its object path, in
// which the last step to a method is the letter M and an index.
func methodSymbol(symbol string) bool {
	_, path, ok := strings.Cut(symbol, "\x00object\x00")
	step := strings.TrimRight(path, "0123456789")
	return ok && step != path && strings.HasSuffix(step, "M") && strings.Contains(step, ".")
}

func (s *snapshot) dependencyDefinition(ctx context.Context, symbol string) (Span, bool, error) {
	memo, found, err := s.dependencyDeclarations(ctx, symbol, false)
	if err != nil || !found {
		return Span{}, false, err
	}
	return memo.find(symbol, ctx.Err())
}

// dependencyMethod returns the fact of a method that a dependency without
// facts declares. The verified source of the dependency supplies it, as it
// does for the definition. The call fails with ErrUnsupported when that source
// is not available, because the index then cannot say which methods of the
// workspace correspond.
func (s *snapshot) dependencyMethod(ctx context.Context, symbol string) (methodFact, error) {
	memo, found, err := s.dependencyDeclarations(ctx, symbol, true)
	if err != nil {
		return methodFact{}, err
	}
	if err := ctx.Err(); err != nil {
		return methodFact{}, err
	}
	fact, declared := memo.methods[symbol]
	if !found || !declared {
		return methodFact{}, fmt.Errorf("%w: the dependency that declares the method could not be verified", ErrUnsupported)
	}
	return fact, nil
}

// dependencyDeclarations returns what the package that symbol names declares.
// With methods set, it checks the package again when the cache holds only its
// declarations. It finds nothing for a package that is not a dependency
// outside the workspace.
func (s *snapshot) dependencyDeclarations(ctx context.Context, symbol string, methods bool) (dependencyMemo, bool, error) {
	if s.dependencyNavigation == nil || !dependencySymbol(symbol) {
		return dependencyMemo{}, false, nil
	}
	path, _, _ := strings.Cut(symbol, "\x00")
	pkg, changed := s.delta[path]
	if !changed {
		pkg = s.base[path]
	}
	if pkg.artifact == nil || pkg.workspace || pkg.canonicalPath(path) != path || pkg.artifact.dependency == nil {
		return dependencyMemo{}, false, nil
	}
	navigation := s.dependencyNavigation
	key := pkg.artifact.key
	cached := func() (dependencyMemo, bool) {
		memo, ok := navigation.cached(key)
		return memo, ok && (!methods || memo.methods != nil || memo.declarations == nil)
	}
	if memo, ok := cached(); ok {
		return memo, true, nil
	}
	select {
	case navigation.coldSlot <- struct{}{}:
		defer func() { <-navigation.coldSlot }()
	case <-ctx.Done():
		return dependencyMemo{}, false, ctx.Err()
	}
	if memo, ok := cached(); ok {
		return memo, true, nil
	}
	memo, stableFailure, err := s.loadDependencyDeclarations(ctx, path, pkg.artifact.dependency)
	if err == nil || stableFailure && ctx.Err() == nil {
		navigation.cache(key, memo)
	}
	return memo, true, nil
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

func (s *snapshot) loadDependencyDeclarations(ctx context.Context, path string, dependency *dependencySource) (dependencyMemo, bool, error) {
	remaining := s.dependencyNavigation.maxBytes
	version, err := dependency.read(ctx, path, s.linkOptions(dependency.dir), &remaining)
	if err != nil {
		return dependencyMemo{}, errors.Is(err, ErrInputBudget), err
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
		return dependencyMemo{}, false, err
	}
	_, info, err := batch.checkTypes(version, nil)
	if err != nil {
		// Parser and checker failures on verified source are stable, provided
		// every import completed. An unavailable import can be transient.
		return dependencyMemo{}, !batch.importFailed, err
	}
	return indexDependencyDeclarations(batch.fset, version.sources, info, batch.packagePaths), false, nil
}

func indexDependencyDeclarations(fset *token.FileSet, sources []source, info *types.Info, packagePaths map[string]string) dependencyMemo {
	data := make(map[string][]byte, len(sources))
	for _, src := range sources {
		data[src.name] = src.data
	}
	memo := dependencyMemo{declarations: make(map[string]Span), methods: make(map[string]methodFact)}
	methods := newMethodBuilder(packagePaths)
	var encoder objectpath.Encoder
	for ident, obj := range info.Defs {
		if obj != nil && obj.Exported() && supported(obj) {
			key := symbolWithPackagePaths(fset, &encoder, obj, packagePaths)
			if dependencySymbol(key) {
				start, end := fset.PositionFor(ident.Pos(), false), fset.PositionFor(ident.End(), false)
				memo.declarations[key] = physicalSpan(start, end, data[start.Filename])
				if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
					memo.methods[key] = methods.declared(fn, key)
				}
			}
		}
	}
	return memo
}
