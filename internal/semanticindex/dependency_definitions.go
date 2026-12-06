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
	"sync/atomic"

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
// and dependency graph. Its memo holds physical spans, never compiler positions.
type dependencySource struct {
	dir          string
	module       *module
	importMap    map[string]string
	files        []dependencyFile
	declarations atomic.Pointer[map[string]Span]
}

type dependencyNavigator struct {
	// A cold declaration check uses its caller's budget and runs independently
	// of publication. Warm requests do not acquire this slot.
	coldSlot chan struct{}
	sizes    types.Sizes
	maxBytes int64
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
// or external inventory scan is needed to recover declarations.
func (d *dependencySource) read(ctx context.Context, path string, remaining *int64) (_ packageVersion, resultErr error) {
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
	dependency := pkg.artifact.dependency
	if memo := dependency.declarations.Load(); memo != nil {
		loc, ok := (*memo)[symbol]
		return loc, ok, ctx.Err()
	}
	navigation := s.dependencyNavigation
	select {
	case navigation.coldSlot <- struct{}{}:
		defer func() { <-navigation.coldSlot }()
	case <-ctx.Done():
		return Span{}, false, ctx.Err()
	}
	memo := dependency.declarations.Load()
	if memo == nil {
		locations, err := s.loadDependencyDeclarations(ctx, path, dependency)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Span{}, false, ctxErr
		}
		if err != nil {
			return Span{}, false, fmt.Errorf("%w: dependency declaration source could not be verified", ErrUnsupported)
		}
		memo = &locations
		dependency.declarations.Store(memo)
	}
	loc, ok := (*memo)[symbol]
	return loc, ok, ctx.Err()
}

func (s *snapshot) loadDependencyDeclarations(ctx context.Context, path string, dependency *dependencySource) (map[string]Span, error) {
	remaining := s.dependencyNavigation.maxBytes
	version, err := dependency.read(ctx, path, &remaining)
	if err != nil {
		return nil, err
	}
	batch := packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), packagePaths: make(map[string]string),
		stats: &Work{StageNanos: make(map[string]int64)}, sizes: s.dependencyNavigation.sizes,
		declarationsOnly: true, readDependency: func(artifact *artifact, path string) (packageVersion, error) {
			if artifact.dependency == nil {
				return packageVersion{}, ErrUnsupported
			}
			return artifact.dependency.read(ctx, path, &remaining)
		}}
	s.eachPackage(func(name string, pkg binding) bool {
		batch.artifacts[name] = pkg.artifact
		batch.packagePaths[name] = pkg.canonicalPath(name)
		return ctx.Err() == nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, info, err := batch.checkTypes(version, nil)
	if err != nil {
		return nil, err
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
	return locations, nil
}
