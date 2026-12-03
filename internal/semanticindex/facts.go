package semanticindex

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/go-extras/goplsd/internal/watch"
)

// Span contains a logical file identity and a zero-based UTF-16 range.
type Span struct {
	File                   string
	StartLine, StartColumn int
	EndLine, EndColumn     int
}

type occurrence struct {
	symbol     string
	start, end int
	supported  bool
}

type artifact struct {
	importerKey    string
	sourceExports  bool
	compilerExport string
	key            string
	local          string
	exports        []byte
	facts          factIndex
	headers        map[string]watch.GoHeader
}

type countingReader struct {
	reader io.Reader
	bytes  int64
}

// compilerExportReader extracts the first __.PKGDEF export section from the
// ordinary archive emitted by `go list -export`. Keeping this narrow parser
// avoids gcexportdata.NewReader, whose compiler-archive support is deprecated
// and scheduled for removal. The Go archive format fixes the member header at
// 60 bytes and places __.PKGDEF first.
func compilerExportReader(input io.Reader) (io.Reader, error) {
	reader := bufio.NewReaderSize(input, 4096)
	first, err := reader.Peek(1)
	if err != nil {
		return nil, err
	}
	if first[0] == 'i' {
		return reader, nil
	}
	magic := make([]byte, len("!<arch>\n"))
	if _, err := io.ReadFull(reader, magic); err != nil {
		return nil, fmt.Errorf("read compiler archive header: %w", err)
	}
	if string(magic) != "!<arch>\n" {
		return nil, errors.New("invalid compiler archive header")
	}
	header := make([]byte, 60)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, fmt.Errorf("read compiler archive member: %w", err)
	}
	if strings.TrimSpace(string(header[:16])) != "__.PKGDEF" || string(header[58:]) != "`\n" {
		return nil, errors.New("compiler archive does not start with __.PKGDEF")
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid compiler archive member size: %w", err)
	}
	if size <= 0 {
		return nil, errors.New("invalid compiler archive member size")
	}
	remaining := size
	readHeader := func() ([]byte, error) {
		line, err := reader.ReadSlice('\n')
		remaining -= int64(len(line))
		if err != nil || remaining < 0 {
			return nil, errors.Join(err, errors.New("invalid compiler object header"))
		}
		return line, nil
	}
	line, err := readHeader()
	if err != nil || !bytes.HasPrefix(line, []byte("go object ")) {
		return nil, errors.Join(err, errors.New("compiler package definition lacks an object header"))
	}
	for {
		marker, err := reader.Peek(2)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(marker, []byte("$$")) {
			break
		}
		if _, err := readHeader(); err != nil {
			return nil, err
		}
	}
	line, err = readHeader()
	if err != nil || string(line) != "$$B\n" {
		return nil, errors.Join(err, errors.New("compiler package definition lacks binary export data"))
	}
	remaining -= int64(len("\n$$\n"))
	if remaining < 0 {
		return nil, errors.New("compiler export data has an invalid size")
	}
	return &io.LimitedReader{R: reader, N: remaining}, nil
}

func (r *countingReader) Read(data []byte) (int, error) {
	n, err := r.reader.Read(data)
	r.bytes += int64(n)
	return n, err
}

type factIndex interface {
	lookup(file string, offset int) (occurrence, bool)
	definition(symbol string) (Span, bool)
	references(symbol string) []Span
	hasMappedLocation(symbol string) bool
}

type plainFacts struct {
	byFile map[string][]occurrence
	defs   map[string]Span
	refs   map[string][]Span
	mapped map[string]struct{}
}

type packageBatch struct {
	sourceImports map[string]packageVersion
	readSources   func([]source) error
	fset          *token.FileSet
	packages      map[string]*types.Package
	artifacts     map[string]*artifact
	stats         *Work
	layout        string
	goHeaders     bool
}

type importer struct {
	batch   *packageBatch
	aliases map[string]string
}

func (i importer) Import(path string) (*types.Package, error) {
	if mapped, ok := i.aliases[path]; ok {
		path = mapped
	}
	return i.batch.load(path)
}

func (b *packageBatch) load(path string) (*types.Package, error) {
	// Loading another export can populate part of this package in the shared
	// identity map. Complete that same package before serving it as an import.
	if pkg := b.packages[path]; pkg != nil && pkg.Complete() {
		return pkg, nil
	}
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	dependency := b.artifacts[path]
	if dependency == nil {
		return nil, errors.New("analyzed dependency is unavailable")
	}
	start := time.Now()
	if dependency.sourceExports {
		// Source checking creates a new package. Replacing a partial package
		// from the deep reader would split the identity of its named types.
		if b.packages[path] != nil {
			return nil, errors.New("source import conflicts with a partially decoded package")
		}
		version, ok := b.sourceImports[path]
		if !ok {
			return nil, errors.New("source for cached dependency is unavailable")
		}
		if err := b.readSources(version.sources); err != nil {
			return nil, err
		}
		pkg, _, err := b.checkTypes(version, nil)
		b.stats.elapsed("source-import", start)
		delete(b.sourceImports, path)
		return pkg, err
	}
	if dependency.compilerExport != "" {
		file, err := os.Open(dependency.compilerExport)
		if err != nil {
			return b.loadSourceFallback(path, start, err)
		}
		counted := &countingReader{reader: file}
		reader, readerErr := compilerExportReader(counted)
		if readerErr != nil {
			return b.loadSourceFallback(path, start, errors.Join(readerErr, file.Close()))
		}
		decoded := maps.Clone(b.packages)
		pkg, readErr := gcexportdata.Read(reader, b.fset, decoded, path)
		loadErr := errors.Join(readErr, file.Close())
		b.stats.CompilerExportLoads++
		b.stats.CompilerExportBytes += counted.bytes
		b.stats.elapsed("compiler-export-load", start)
		if loadErr != nil {
			return b.loadSourceFallback(path, start, loadErr)
		}
		maps.Copy(b.packages, decoded)
		delete(b.sourceImports, path)
		return pkg, nil
	}
	pkg, err := gcexportdata.Read(bytes.NewReader(dependency.exports), b.fset, b.packages, path)
	b.stats.elapsed("rehydration", start)
	return pkg, err
}

func (b *packageBatch) loadSourceFallback(path string, start time.Time, cause error) (*types.Package, error) {
	version, ok := b.sourceImports[path]
	if !ok {
		return nil, cause
	}
	if err := b.readSources(version.sources); err != nil {
		return nil, errors.Join(cause, err)
	}
	pkg, _, err := b.checkTypes(version, nil)
	b.stats.elapsed("compiler-export-fallback", start)
	delete(b.sourceImports, path)
	return pkg, err
}

func (b *packageBatch) check(version packageVersion) (*artifact, error) {
	result := &artifact{key: version.key, local: version.local}
	if version.input.ImportPath == "unsafe" {
		return result, nil
	}
	pkg, info, err := b.checkTypes(version, result)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	// A deep export can also embed declarations from a dependency. Keep the
	// same type-checked package graph for all consumers of a source-only export.
	for _, imported := range pkg.Imports() {
		if dependency := b.artifacts[imported.Path()]; dependency != nil && dependency.sourceExports {
			result.sourceExports = true
			break
		}
	}
	result.sourceExports = result.sourceExports || needsSourceExports(pkg)
	if !result.sourceExports {
		var encoded bytes.Buffer
		if err := gcexportdata.Write(&encoded, b.fset, pkg); err != nil {
			return nil, err
		}
		result.exports = encoded.Bytes()
		b.stats.SerialBytes += int64(len(result.exports))
	}
	b.stats.elapsed("export-serialization", start)
	if info != nil {
		start = time.Now()
		plain := &plainFacts{}
		plain.index(b.fset, version.sources, info)
		b.stats.elapsed("fact-index", start)
		result.facts = plain
		if b.layout != "plain" {
			start = time.Now()
			dense, err := pack(plain, b.layout == "postings")
			if err != nil {
				return nil, err
			}
			b.stats.FactBytes += int64(dense.postingBytes())
			b.stats.elapsed("layout-encoding", start)
			result.facts = dense
		}
	}
	return result, nil
}

// A cache-hit dependency only needs Go types during import. Its published
// facts and headers were already checked against the current artifact key.
func (b *packageBatch) checkTypes(version packageVersion, result *artifact) (*types.Package, *types.Info, error) {
	start := time.Now()
	files := make([]*ast.File, 0, len(version.sources))
	for _, src := range version.sources {
		b.stats.Parses++
		file, err := parser.ParseFile(b.fset, src.name, src.data, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, file)
		if result != nil && b.goHeaders && !strings.HasPrefix(src.name, "external:") {
			if header := watch.ProveGoHeader(src.data); header.Bytes != 0 {
				if result.headers == nil {
					result.headers = make(map[string]watch.GoHeader, len(version.sources))
				}
				result.headers[src.name] = header
			}
		}
	}
	b.stats.elapsed("parse", start)
	config := types.Config{Importer: importer{b, version.input.ImportMap}, Sizes: types.SizesFor("gc", "amd64")}
	if m := version.input.Module; m != nil && m.GoVersion != "" {
		config.GoVersion = "go" + m.GoVersion
	}
	var info *types.Info
	if result != nil && (!version.input.DepOnly || len(version.sources) != 0 && !strings.HasPrefix(version.sources[0].name, "external:")) {
		info = &types.Info{
			Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object),
			Implicits: make(map[ast.Node]types.Object),
		}
	}
	start = time.Now()
	b.stats.TypeChecks++
	pkg, err := config.Check(version.input.ImportPath, b.fset, files, info)
	b.stats.elapsed("type-check", start)
	if err != nil {
		return nil, nil, err
	}
	b.packages[pkg.Path()] = pkg
	return pkg, info, nil
}

func symbol(fset *token.FileSet, encoder *objectpath.Encoder, obj types.Object) string {
	if obj == nil || obj.Pkg() == nil || !obj.Pos().IsValid() {
		return ""
	}
	if obj.Parent() == obj.Pkg().Scope() {
		return obj.Pkg().Path() + "\x00package\x00" + obj.Name()
	}
	if name, err := encoder.For(obj); err == nil {
		return obj.Pkg().Path() + "\x00object\x00" + string(name)
	}
	pos := fset.PositionFor(obj.Pos(), false)
	return obj.Pkg().Path() + "\x00local\x00" + pos.String()
}

func supported(obj types.Object) bool {
	if obj == nil || obj.Name() == "_" {
		return false
	}
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Signature().Recv() == nil
	case *types.Var:
		return !obj.IsField()
	case *types.Const, *types.TypeName, *types.Label:
		return true
	default:
		return false
	}
}

func utf16Column(line []byte) int {
	column := 0
	for len(line) > 0 {
		character, width := utf8.DecodeRune(line)
		column++
		if character > 0xffff {
			column++
		}
		line = line[width:]
	}
	return column
}

func recordSwitchDeclarations(info *types.Info) {
	// Go assigns each case binding the header identifier's position. They
	// have different types but share the declaration and reference group.
	bindings := make(map[token.Pos]types.Object)
	for node, object := range info.Implicits {
		if _, isCase := node.(*ast.CaseClause); isCase && object != nil {
			bindings[object.Pos()] = object
		}
	}
	if len(bindings) == 0 {
		return
	}
	for ident, object := range info.Defs {
		if binding := bindings[ident.Pos()]; object == nil && binding != nil {
			info.Defs[ident] = binding
		}
	}
}

func (a *plainFacts) index(fset *token.FileSet, sources []source, info *types.Info) {
	recordSwitchDeclarations(info)
	data := make(map[string][]byte, len(sources))
	for _, src := range sources {
		data[src.name] = src.data
	}
	a.byFile = make(map[string][]occurrence)
	a.defs = make(map[string]Span)
	a.refs = make(map[string][]Span)
	// Release the type objects and encoder once this package has been indexed.
	var encoder objectpath.Encoder
	keys := make(map[types.Object]string)
	for _, declared := range []bool{true, false} {
		identifiers := info.Uses
		if declared {
			identifiers = info.Defs
		}
		for ident, obj := range identifiers {
			if declared && !supported(obj) && supported(info.Uses[ident]) {
				// An embedded field token doubles as a use of its type.
				continue
			}
			var key string
			if supported(obj) {
				var cached bool
				key, cached = keys[obj]
				if !cached {
					key = symbol(fset, &encoder, obj)
					keys[obj] = key
				}
			}
			start := fset.PositionFor(ident.Pos(), false)
			end := fset.PositionFor(ident.End(), false)
			if key != "" && (start != fset.PositionFor(ident.Pos(), true) || end != fset.PositionFor(ident.End(), true)) {
				if a.mapped == nil {
					a.mapped = make(map[string]struct{})
				}
				a.mapped[key] = struct{}{}
			}
			body := data[start.Filename]
			location := Span{
				File:        start.Filename,
				StartLine:   start.Line - 1,
				StartColumn: utf16Column(body[start.Offset-start.Column+1 : start.Offset]),
				EndLine:     end.Line - 1,
				EndColumn:   utf16Column(body[end.Offset-end.Column+1 : end.Offset]),
			}
			site := occurrence{key, start.Offset, end.Offset, key != ""}
			a.byFile[location.File] = append(a.byFile[location.File], site)
			if site.supported {
				if declared {
					a.defs[key] = location
				} else {
					a.refs[key] = append(a.refs[key], location)
				}
			}
		}
	}
	for file := range a.byFile {
		slices.SortFunc(a.byFile[file], func(a, b occurrence) int { return cmp.Compare(a.start, b.start) })
	}
}

func (a *plainFacts) lookup(file string, offset int) (occurrence, bool) {
	sites := a.byFile[file]
	at, _ := slices.BinarySearchFunc(sites, offset, func(site occurrence, point int) int {
		switch {
		case site.end <= point:
			return -1
		case site.start > point:
			return 1
		default:
			return 0
		}
	})
	if at == len(sites) || sites[at].start > offset || offset >= sites[at].end {
		return occurrence{}, false
	}
	return sites[at], true
}

func (a *plainFacts) definition(symbol string) (Span, bool) {
	value, ok := a.defs[symbol]
	return value, ok
}

func (a *plainFacts) references(symbol string) []Span {
	return a.refs[symbol]
}

func (a *plainFacts) hasMappedLocation(symbol string) bool {
	_, ok := a.mapped[symbol]
	return ok
}
