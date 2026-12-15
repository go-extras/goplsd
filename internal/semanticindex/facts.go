package semanticindex

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/go-extras/goplsd/internal/semanticindex/methodfingerprint"
	"github.com/go-extras/goplsd/internal/watch"
)

// Span contains a logical file identity and a zero-based UTF-16 range.
type Span struct {
	File                   string
	StartLine, StartColumn int
	EndLine, EndColumn     int
}

type occurrence struct {
	symbol       string
	start, end   int
	supported    bool
	instantiated bool
}

type selectedOccurrence struct {
	occurrence
	definition string
}

type receiverMethodSet struct {
	methods         []*methodDescriptor
	isInterface     bool
	searchCandidate bool
	// localOnly marks a type parameter or a function-local type. Native
	// gopls leaves both out of its cross-package method-set index, so such
	// a receiver corresponds only in the declaring package of the queried
	// method. See localCorresponding.
	localOnly bool
	refusal   methodRefusal
}

type methodDescriptor struct {
	id, fingerprint string
	tricky          bool
	refusal         methodRefusal
	tree            atomic.Pointer[methodfingerprint.Tree]
}

type methodRefusal uint8

const (
	methodSupported methodRefusal = iota
	methodLocalNamedType
	methodConstraintInterface
	methodGenericFunctionSignature
	// The refusals below are reported only by a query. Artifacts never store
	// them, and readRefusal refuses them.
	methodAnonymousInterfaceUse
	methodExternalInterfaceUse
	methodExternalConcreteUse
	methodGenericInstanceUse
)

func (reason methodRefusal) String() string {
	switch reason {
	case methodSupported:
		return ""
	case methodLocalNamedType:
		return "function-local named type identity"
	case methodConstraintInterface:
		return "constraint interface identity"
	case methodGenericFunctionSignature:
		return "generic function signature"
	case methodAnonymousInterfaceUse:
		return "anonymous interface use in the declaring package"
	case methodExternalInterfaceUse:
		return "external named interface use in the declaring package"
	case methodExternalConcreteUse:
		return "external concrete type use in the declaring package"
	case methodGenericInstanceUse:
		return "generic type instance use in the declaring package"
	default:
		return "unproved type identity"
	}
}

func firstMethodRefusal(reasons ...methodRefusal) methodRefusal {
	for _, reason := range reasons {
		if reason != methodSupported {
			return reason
		}
	}
	return methodSupported
}

type methodFact struct {
	symbol     string
	descriptor *methodDescriptor
	receiver   *receiverMethodSet
}

type methodIndex struct {
	facts       []methodFact
	memberships []methodFact
	// anonymousUses holds each method of an anonymous interface that the
	// package selects, whether the interface is a literal, an alias of one,
	// or a type parameter constraint, and wherever it is declared. Native
	// gopls searches the declaring package of a queried method for uses of
	// any corresponding method, but no package records an anonymous
	// interface as a candidate. See interfaceUseTargets.
	anonymousUses []methodFact
	// externalUses holds each method of a named interface declared in
	// another package, or predeclared like error, that the package selects,
	// directly or through an alias, an embedding, or a type parameter
	// constraint. Such an interface is a candidate only when its own
	// package is an indexed workspace package. See interfaceUseTargets.
	externalUses []methodFact
	// concreteUses holds the methods of concrete types declared in another
	// package that the package selects and that correspond to an interface
	// method it declares. Native gopls finds such a use only in the package
	// that declares the interface, and a concrete type never corresponds to
	// another one, so no other use can matter to a query. The receivers keep
	// only the methods that the interfaces of the package name. See
	// recordConcreteUses and concreteUseTargets.
	concreteUses []methodFact
}

// lists returns every list of method facts in the order of the artifact.
func (m *methodIndex) lists() [][]methodFact {
	return [][]methodFact{m.facts, m.memberships, m.anonymousUses, m.externalUses, m.concreteUses}
}

type methodBuilder struct {
	descriptors map[*types.Func]*methodDescriptor
	receivers   map[types.Object]*receiverMethodSet
	members     map[*receiverMethodSet][]*types.Func
	// interfaces holds the receivers of interface uses, keyed by an
	// anonymous *types.Interface or by a *types.Named, which may be an
	// instance of a generic interface.
	interfaces map[types.Type]*receiverMethodSet
	// concrete holds the key of each method of another package's concrete
	// type that the package selects, until recordConcreteUses.
	concrete     map[*types.Func]string
	used         map[*types.Func]struct{}
	packagePaths map[string]string
}

type artifact struct {
	dependency     *dependencySource
	importerKey    string
	sourceExports  bool
	compilerExport string
	// exportPending marks a dependency loaded from a compiler export that
	// its discovery deferred; packageBatch.compilerExport finds it.
	exportPending bool
	key           string
	local         string
	exports       []byte
	facts         factIndex
	headers       map[string]watch.GoHeader
	// pinned holds the verified source of a package outside the checkout
	// that only its source can export. An importer checks it again from
	// these bytes: the files may change after the inventory observed them,
	// and a pinned context does not read them again.
	pinned []source
}

// pinSources returns the read sources of a package for artifact.pinned.
func pinSources(sources []source) []source {
	pinned := make([]source, len(sources))
	for i, src := range sources {
		pinned[i] = source{name: src.name, data: src.data}
	}
	return pinned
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
	lookup(file string, offset int) (selectedOccurrence, bool)
	definition(symbol string) (Span, bool)
	references(symbol string) []Span
	methodFacts() *methodIndex
}

type plainFacts struct {
	byFile              map[string][]occurrence
	defs                map[string]Span
	refs                map[string][]Span
	definitionOverrides map[string]map[int]string
	methods             methodIndex
}

type packageBatch struct {
	sourceImports map[string]packageVersion
	packagePaths  map[string]string
	readSources   func([]source) error
	fset          *token.FileSet
	packages      map[string]*types.Package
	artifacts     map[string]*artifact
	stats         *Work
	sizes         types.Sizes
	layout        string
	goHeaders     bool
	vendorRoot    string

	declarationsOnly bool
	importFailed     bool
	readDependency   func(*artifact, string) (packageVersion, error)
	// apiDigests holds, by import path, the digest of export data without
	// positions for each observed package this batch checked; see digestAPI.
	apiDigests map[string][sha256.Size]byte
	// compilerExport returns the export file of the pending dependency at
	// path, or "" when there is none and its source must be checked.
	compilerExport func(path string) (string, error)
	// completePending replaces the pending dependencies without an export by
	// artifacts with export data of their own. A batch without it checks the
	// types of such a dependency only.
	completePending func() error
	// checkedPending holds, by import path, the artifacts that a build
	// checked from source for pending dependencies without an export.
	checkedPending map[string]*artifact
	// facts indexes the facts of checked packages beside later checks. A
	// batch without it indexes them during the check.
	facts *factJobs
	// checks runs the checks of a build on workers; see dispatcher. A batch
	// without it checks one package at a time.
	checks *dispatcher
}

type importer struct {
	batch   *packageBatch
	aliases map[string]string
}

func (i importer) Import(path string) (*types.Package, error) {
	if mapped, ok := i.aliases[path]; ok {
		path = mapped
	}
	pkg, err := i.batch.load(path)
	if err != nil && i.batch.declarationsOnly {
		i.batch.importFailed = true
	}
	return pkg, err
}

// load returns the package at path for a checker. A batch keeps one package
// for each path, so every checker that imports it gets the same types.
//
// The export data of a package is deep: it holds the declarations of other
// packages that its API uses. Decoding it adds those to the packages already
// in b.packages, which completes or extends a package that another export
// populated in part, or creates such a part. While other checks run, see
// prepareDecode, no decode may change a package that they can reach.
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
		version, err := b.importSource(dependency, path)
		if err != nil {
			return nil, err
		}
		pkg, _, err := b.checkTypes(version, nil)
		b.stats.elapsed("source-import", start)
		if err != nil {
			// The next import checks it again and fails the same way.
			return nil, err
		}
		delete(b.sourceImports, path)
		return pkg, nil
	}
	export := dependency.compilerExport
	if export == "" && dependency.exportPending && b.compilerExport != nil {
		var err error
		if export, err = b.compilerExport(path); err != nil {
			return nil, err
		}
	}
	if export == "" && dependency.exportPending {
		if b.completePending != nil {
			// Another pending dependency can fail after this one is checked.
			// The build reports that failure at its own position, so it does
			// not fail the import of this one.
			noted := b.checks.exportErr()
			err := b.completePending()
			if !b.artifacts[path].exportPending {
				b.checks.resetExportErr(noted)
				return b.load(path)
			}
			if err != nil {
				return nil, err
			}
		}
		return b.loadSourceFallback(path, start, errors.New("dependency has no compiler export"))
	}
	shared, err := b.prepareDecode(path)
	if err != nil {
		return nil, err
	}
	// A pending dependency that prepareDecode completed may have imported it.
	if pkg := b.packages[path]; pkg != nil && pkg.Complete() {
		return pkg, nil
	}
	decode := func(read func()) {
		if shared {
			b.facts.decode(read)
		} else {
			read()
		}
	}
	if export != "" {
		file, err := os.Open(export) // #nosec G304 -- go list reported this compiler export for the build's graph.
		if err != nil {
			return b.loadSourceFallback(path, start, err)
		}
		counted := &countingReader{reader: file}
		reader, readerErr := compilerExportReader(counted)
		if readerErr != nil {
			return b.loadSourceFallback(path, start, errors.Join(readerErr, file.Close()))
		}
		decoded := maps.Clone(b.packages)
		var pkg *types.Package
		var readErr error
		decode(func() { pkg, readErr = gcexportdata.Read(reader, b.fset, decoded, path) })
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
	var pkg *types.Package
	decode(func() { pkg, err = readLocalExport(dependency.exports, b.fset, b.packages, path) })
	b.stats.elapsed("rehydration", start)
	return pkg, err
}

// prepareDecode readies b.packages for decoding the export data of path. It
// reports whether the decode can change a package that already exists, in
// which case it must exclude every reader of packages.
//
// Without other checks running, a decode works as in a build that checks one
// package at a time, and only fact jobs must wait. Otherwise prepareDecode
// first loads the dependencies of path, so that the decode finds everything
// it refers to in complete packages and only creates the package at path. If
// that package exists in part, or a dependency fails to load as its own
// package, the decode waits until every other check is paused in an import.
func (b *packageBatch) prepareDecode(path string) (bool, error) {
	if b.checks == nil || b.checks.alone() {
		return true, nil
	}
	noted := b.checks.exportErr()
	for _, dependency := range b.checks.dependencies(path) {
		// A canceled build loads nothing more; a decode in progress ends.
		if err := b.checks.ctx.Err(); err != nil {
			return true, err
		}
		if _, err := b.load(dependency); err != nil {
			// The deep export of path may still serve the import, as it
			// does in a build that checks one package at a time, so this
			// failure is not the check's.
			b.checks.resetExportErr(noted)
			return true, b.checks.quiesceFor(path)
		}
	}
	if err := b.checks.ctx.Err(); err != nil {
		return true, err
	}
	if b.packages[path] == nil {
		return false, nil
	}
	return true, b.checks.quiesceFor(path)
}

func (b *packageBatch) importSource(dependency *artifact, path string) (packageVersion, error) {
	if version, ok := b.sourceImports[path]; ok {
		if dependency != nil && dependency.pinned != nil {
			// The artifact key covers these bytes.
			version.sources = dependency.pinned
			return version, nil
		}
		err := b.readSources(version.sources)
		return version, err
	}
	if b.readDependency != nil {
		return b.readDependency(dependency, path)
	}
	return packageVersion{}, errors.New("source for cached dependency is unavailable")
}

func (b *packageBatch) loadSourceFallback(path string, start time.Time, cause error) (*types.Package, error) {
	if _, ok := b.sourceImports[path]; !ok && b.readDependency == nil {
		return nil, cause
	}
	version, err := b.importSource(b.artifacts[path], path)
	if err != nil {
		return nil, errors.Join(cause, err)
	}
	pkg, _, err := b.checkTypes(version, nil)
	b.stats.elapsed("compiler-export-fallback", start)
	if err != nil {
		// The next import checks it again and fails the same way.
		return nil, err
	}
	delete(b.sourceImports, path)
	return pkg, nil
}

// checkPending checks a pending dependency without a compiler export from
// its verified source, as an artifact with its own export data, which
// replaces the stub in the build. Later builds then import it without
// reading its source again, which may have changed outside the checkout
// since the inventory observed it.
func (b *packageBatch) checkPending(dependency *artifact, path string, parsed *parsedPackage) error {
	start := time.Now()
	version, ok := b.sourceImports[path]
	if ok && parsed != nil {
		version.sources, version.files = parsed.sources, parsed.files
	} else {
		var err error
		if version, err = b.importSource(dependency, path); err != nil {
			return err
		}
	}
	checked, err := b.check(version)
	b.stats.elapsed("uncached-export-check", start)
	if err != nil {
		return err
	}
	checked.importerKey, checked.dependency = dependency.importerKey, dependency.dependency
	delete(b.sourceImports, path)
	b.artifacts[path] = checked
	b.checkedPending[path] = checked
	return nil
}

// digestAPI returns the digest of pkg's API, which keys its importers.
// Importers depend on the package's API, not on where it is declared or on
// how its imports were loaded: their facts name imported objects by package
// and object path. A package checked against restored imports must give its
// importers the same key as the same package checked against checked ones,
// and a line added above a declaration must not rebuild every importer.
func digestAPI(pkg *types.Package, stats *Work) ([sha256.Size]byte, error) {
	start := time.Now()
	defer stats.elapsed("api-digest", start)
	sum := sha256.New()
	counted := &countingWriter{writer: sum}
	if err := writeAPI(counted, pkg); err != nil {
		return [sha256.Size]byte{}, err
	}
	stats.BytesHashed += counted.bytes
	return [sha256.Size]byte(sum.Sum(nil)), nil
}

type countingWriter struct {
	writer io.Writer
	bytes  int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (b *packageBatch) check(version packageVersion) (*artifact, error) {
	checked, err := b.checkPackage(version, importer{b, version.input.ImportMap}, b.importsSourceExports, b.stats)
	if err != nil {
		return nil, err
	}
	b.record(version.input.ImportPath, checked)
	if checked.index != nil {
		if err := b.facts.run(b.stats, checked.index); err != nil {
			return nil, err
		}
	}
	return checked.artifact, nil
}

// importsSourceExports reports whether the batch imports the package at path
// from its source.
func (b *packageBatch) importsSourceExports(path string) bool {
	dependency := b.artifacts[path]
	return dependency != nil && dependency.sourceExports
}

// checkedPackage is the result of checkPackage.
type checkedPackage struct {
	artifact *artifact
	// pkg serves the importers of the package. It is nil for unsafe.
	pkg *types.Package
	// api is the digest of the package's API when apiKnown; see digestAPI.
	api      [sha256.Size]byte
	apiKnown bool
	// index fills the facts of artifact, or is nil when it keeps none. A
	// batch runs it with facts.run.
	index func(*Work) error
}

// record adds a package checked from source to the batch.
func (b *packageBatch) record(path string, checked checkedPackage) {
	if checked.pkg != nil {
		b.packages[path] = checked.pkg
	}
	if checked.apiKnown {
		if b.apiDigests == nil {
			b.apiDigests = make(map[string][sha256.Size]byte)
		}
		b.apiDigests[path] = checked.api
	}
}

// checkPackage checks version and builds its artifact without changing the
// batch, so a worker can run it beside other checks: imports come from imp,
// sourceExports reports which imported packages come from source, and the
// counters go to stats.
func (b *packageBatch) checkPackage(version packageVersion, imp types.Importer, sourceExports func(string) bool, stats *Work,
) (checkedPackage, error) {
	result := &artifact{key: version.key, local: version.local}
	checked := checkedPackage{artifact: result}
	if version.input.ImportPath == "unsafe" {
		return checked, nil
	}
	pkg, info, err := b.typeCheck(version, result, imp, stats)
	if err != nil {
		return checkedPackage{}, err
	}
	checked.pkg = pkg
	start := time.Now()
	// A deep export can also embed declarations from a dependency. Keep the
	// same type-checked package graph for all consumers of a source-only export.
	inheritedSourceExports := slices.ContainsFunc(pkg.Imports(), func(imported *types.Package) bool {
		return sourceExports(imported.Path())
	})
	ownSourceExports := needsSourceExports(pkg)
	result.sourceExports = inheritedSourceExports || ownSourceExports
	if !result.sourceExports {
		var encoded bytes.Buffer
		err := writeLocalExport(&encoded, b.fset, pkg)
		switch {
		case errors.Is(err, errArtifactLayout):
			// The package still has checked facts. If a future Go
			// representation exceeds our bounds, import it from source.
			result.sourceExports = true
			ownSourceExports = true
		case err != nil:
			return checkedPackage{}, err
		default:
			result.exports = encoded.Bytes()
			stats.SerialBytes += int64(len(result.exports))
		}
	}
	stats.elapsed("export-serialization", start)
	if result.sourceExports && strings.HasPrefix(version.identity.Directory, "external:") {
		result.pinned = pinSources(version.sources)
	}
	// A source-only dependency affects how its importer loads types. Its
	// complete dependency key still protects the digest of the importer's API.
	if !ownSourceExports && version.observed {
		if checked.api, err = digestAPI(pkg, stats); err != nil {
			return checkedPackage{}, err
		}
		checked.apiKnown = true
	}
	if info != nil {
		checked.index = func(stats *Work) error {
			start := time.Now()
			plain := &plainFacts{}
			if b.vendoredDependency(version.input) {
				declarations := indexDependencyDeclarations(b.fset, version.sources, info, b.packagePaths)
				plain.defs = declarations.declarations
				plain.byFile = make(map[string][]occurrence)
				// The layout assigns file IDs from byFile, even without query sites.
				for _, span := range plain.defs {
					plain.byFile[span.File] = nil
				}
				for _, fact := range declarations.methods {
					plain.methods.facts = append(plain.methods.facts, fact)
				}
				plain.methods.finish()
			} else {
				plain.index(b.fset, version.sources, info, pkg, b.packagePaths)
			}
			stats.elapsed("fact-index", start)
			result.facts = plain
			if b.layout == "plain" {
				return nil
			}
			start = time.Now()
			dense, err := pack(plain, b.layout == "postings")
			if err != nil {
				return err
			}
			stats.FactBytes += int64(dense.postingBytes())
			stats.elapsed("layout-encoding", start)
			result.facts = dense
			return nil
		}
	}
	return checked, nil
}

// parseSources parses the files of one package.
func parseSources(fset *token.FileSet, sources []source, stats *Work) ([]*ast.File, error) {
	defer stats.elapsed("parse", time.Now())
	files := make([]*ast.File, 0, len(sources))
	for _, src := range sources {
		stats.Parses++
		file, err := parseSource(fset, src)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// A cache-hit dependency only needs Go types during import. Its published
// facts and headers were already checked against the current artifact key.
func (b *packageBatch) checkTypes(version packageVersion, result *artifact) (*types.Package, *types.Info, error) {
	pkg, info, err := b.typeCheck(version, result, importer{b, version.input.ImportMap}, b.stats)
	if err != nil {
		return nil, nil, err
	}
	b.packages[version.input.ImportPath] = pkg
	return pkg, info, nil
}

// typeCheck parses and checks version with imports from imp, and adds the
// work to stats. It changes neither the batch nor its packages.
func (b *packageBatch) typeCheck(version packageVersion, result *artifact, imp types.Importer, stats *Work,
) (*types.Package, *types.Info, error) {
	files := version.files
	if files == nil {
		var err error
		if files, err = parseSources(b.fset, version.sources, stats); err != nil {
			return nil, nil, err
		}
	}
	for _, src := range version.sources {
		if result != nil && b.goHeaders && version.observed {
			if header, ok := watch.ProveGoHeader(src.data); ok {
				if result.headers == nil {
					result.headers = make(map[string]watch.GoHeader, len(version.sources))
				}
				result.headers[src.name] = header
			}
		}
	}
	var info *types.Info
	if b.declarationsOnly || result != nil && b.vendoredDependency(version.input) {
		info = &types.Info{Defs: make(map[*ast.Ident]types.Object)}
	} else if result != nil && (!version.input.DepOnly || len(version.sources) != 0 &&
		!strings.HasPrefix(version.sources[0].name, "external:")) {
		info = &types.Info{
			Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object),
			Implicits: make(map[ast.Node]types.Object),
		}
	}
	// Without facts to index, only the declarations matter. gopls leaves out
	// the function bodies of such packages too.
	config := types.Config{Importer: imp, Sizes: b.sizes, IgnoreFuncBodies: b.declarationsOnly || info == nil}
	if m := version.input.Module; m != nil && m.GoVersion != "" {
		config.GoVersion = "go" + m.GoVersion
	}
	start := time.Now()
	stats.TypeChecks++
	pkg, err := config.Check(version.input.ImportPath, b.fset, files, info)
	stats.elapsed("type-check", start)
	if err != nil {
		return nil, nil, err
	}
	return pkg, info, nil
}

// Vendored dependencies can supply declarations and declared method facts.
// Navigation starts in workspace packages, which also supply the references.
func (b *packageBatch) vendoredDependency(input packageInput) bool {
	return input.DepOnly && b.vendorRoot != "" && watch.Within(b.vendorRoot, input.Dir)
}

func canonicalPackagePath(paths map[string]string, pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	if canonical := paths[pkg.Path()]; canonical != "" {
		return canonical
	}
	return pkg.Path()
}

func symbol(fset *token.FileSet, encoder *objectpath.Encoder, obj types.Object) string {
	return symbolWithPackagePaths(fset, encoder, obj, nil)
}

func symbolWithPackagePaths(fset *token.FileSet, encoder *objectpath.Encoder, obj types.Object, packagePaths map[string]string) string {
	obj = originObject(obj)
	if obj == nil || obj.Pkg() == nil || !obj.Pos().IsValid() {
		return ""
	}
	packagePath := canonicalPackagePath(packagePaths, obj.Pkg())
	if obj.Parent() == obj.Pkg().Scope() {
		return packagePath + "\x00package\x00" + obj.Name()
	}
	// Methods and fields must survive export-data round trips. Export data does
	// not preserve their source columns, and multiple fields may share one line.
	if path, err := encoder.For(obj); err == nil {
		return packagePath + "\x00object\x00" + string(path)
	}
	// Object paths intentionally exclude local bindings. Their logical source
	// position is stable across independently checked copies of the same content.
	pos := fset.PositionFor(obj.Pos(), false)
	return packagePath + localSymbol + pos.String()
}

// localSymbol separates a package path from the source position in the
// symbol of an object without an object path.
const localSymbol = "\x00local\x00"

func originObject(obj types.Object) types.Object {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Origin()
	case *types.Var:
		return obj.Origin()
	default:
		return obj
	}
}

func supported(obj types.Object) bool {
	if obj == nil || obj.Name() == "_" {
		return false
	}
	switch obj.(type) {
	case *types.Func:
		return true
	case *types.Var:
		return true
	case *types.Const, *types.TypeName, *types.Label:
		return true
	default:
		return false
	}
}

func methodSignature(fn *types.Func, packagePaths map[string]string) (fingerprint string, tricky bool, refusal methodRefusal) {
	signature := fn.Signature()
	withoutReceiver := types.NewSignatureType(nil, nil, nil,
		signature.Params(), signature.Results(), signature.Variadic())
	fingerprint, tricky = methodfingerprint.EncodeWithQualifier(withoutReceiver, func(pkg *types.Package) string {
		return canonicalPackagePath(packagePaths, pkg)
	})
	if signature.TypeParams().Len() != 0 {
		refusal = methodGenericFunctionSignature
	} else {
		refusal = firstMethodRefusal(unsupportedMethodType(signature.Params()), unsupportedMethodType(signature.Results()))
	}
	return fingerprint, tricky, refusal
}

// unsupportedMethodType identifies type identities that cannot be represented
// stably in a package artifact. Generic receiver parameters and structural
// interfaces are handled by method fingerprints; function-local named types
// and constraint interfaces remain fail-closed.
func unsupportedMethodType(value types.Type) methodRefusal {
	seen := make(map[types.Type]struct{})
	var visit func(types.Type) methodRefusal
	visit = func(value types.Type) methodRefusal {
		if value == nil {
			return methodSupported
		}
		if _, ok := seen[value]; ok {
			return methodSupported
		}
		seen[value] = struct{}{}
		switch value := value.(type) {
		case *types.Alias:
			return visit(types.Unalias(value))
		case *types.TypeParam:
			return methodSupported
		case *types.Union:
			return methodConstraintInterface
		case *types.Array:
			return visit(value.Elem())
		case *types.Slice:
			return visit(value.Elem())
		case *types.Pointer:
			return visit(value.Elem())
		case *types.Map:
			return firstMethodRefusal(visit(value.Key()), visit(value.Elem()))
		case *types.Chan:
			return visit(value.Elem())
		case *types.Named:
			object := value.Obj()
			if object == types.Universe.Lookup("error") {
				return methodSupported
			}
			if object == nil || object.Pkg() == nil || object.Parent() != object.Pkg().Scope() {
				return methodLocalNamedType
			}
			for argument := range value.TypeArgs().Types() {
				if reason := visit(argument); reason != methodSupported {
					return reason
				}
			}
		case *types.Signature:
			if value.TypeParams().Len() != 0 {
				return methodGenericFunctionSignature
			}
			return firstMethodRefusal(visit(value.Params()), visit(value.Results()))
		case *types.Struct:
			for field := range value.Fields() {
				if reason := visit(field.Type()); reason != methodSupported {
					return reason
				}
			}
		case *types.Tuple:
			for variable := range value.Variables() {
				if reason := visit(variable.Type()); reason != methodSupported {
					return reason
				}
			}
		case *types.Interface:
			value.Complete()
			if !value.IsMethodSet() {
				return methodConstraintInterface
			}
			for method := range value.Methods() {
				if reason := visit(method.Signature()); reason != methodSupported {
					return reason
				}
			}
		}
		return methodSupported
	}
	return visit(value)
}

func methodID(fn *types.Func, packagePaths map[string]string) string {
	pkg := fn.Pkg()
	if pkg == nil {
		return fn.Name()
	}
	canonical := types.NewPackage(canonicalPackagePath(packagePaths, pkg), pkg.Name())
	return types.Id(canonical, fn.Name())
}

func effectiveReceiver(receiver types.Type) types.Type {
	if !types.IsInterface(receiver) {
		if _, pointer := receiver.(*types.Pointer); !pointer {
			receiver = types.NewPointer(receiver)
		}
	}
	return receiver
}

func effectiveMethodReceiver(fn *types.Func) types.Type {
	return effectiveReceiver(fn.Signature().Recv().Type())
}

func receiverOwner(fn *types.Func) types.Object {
	receiver := fn.Signature().Recv().Type()
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = pointer.Elem()
	}
	switch receiver := receiver.(type) {
	case *types.Named:
		return receiver.Origin().Obj()
	case *types.Alias:
		return receiver.Obj()
	default:
		return nil
	}
}

func (b *methodBuilder) describe(fn *types.Func) *methodDescriptor {
	if descriptor := b.descriptors[fn]; descriptor != nil {
		return descriptor
	}
	fingerprint, tricky, refusal := methodSignature(fn, b.packagePaths)
	descriptor := &methodDescriptor{
		id: methodID(fn, b.packagePaths), fingerprint: fingerprint, tricky: tricky, refusal: refusal,
	}
	b.descriptors[fn] = descriptor
	return descriptor
}

func (b *methodBuilder) addReceiverMethod(result *receiverMethodSet, function *types.Func) {
	if function == nil {
		return
	}
	method := function
	result.methods = append(result.methods, b.describe(method))
	b.members[result] = append(b.members[result], method)
}

func (b *methodBuilder) addReceiverMethods(result *receiverMethodSet, receiver types.Type) {
	base := receiver
	if pointer, ok := base.(*types.Pointer); ok {
		base = pointer.Elem()
	}
	if named, ok := base.(*types.Named); ok {
		if underlying, ok := named.Underlying().(*types.Interface); ok {
			underlying.Complete()
			for method := range underlying.Methods() {
				b.addReceiverMethod(result, method)
			}
			return
		}
		direct := true
		if underlying, ok := named.Underlying().(*types.Struct); ok {
			for field := range underlying.Fields() {
				if field.Embedded() {
					direct = false
					break
				}
			}
		}
		if direct {
			for method := range named.Methods() {
				b.addReceiverMethod(result, method)
			}
			return
		}
	}
	for selection := range types.NewMethodSet(receiver).Methods() {
		function, ok := selection.Obj().(*types.Func)
		if ok {
			b.addReceiverMethod(result, function)
		}
	}
}

func (b *methodBuilder) newReceiverMethodSet(receiver types.Type) *receiverMethodSet {
	result := &receiverMethodSet{isInterface: types.IsInterface(receiver), searchCandidate: true}
	base := receiver
	if pointer, ok := base.(*types.Pointer); ok {
		base = pointer.Elem()
	}
	// Match the native gopls method-set index: an alias can be the query
	// receiver, but aliases are not independently indexed as candidates.
	// This preserves the asymmetry of gopls's cross-package search without
	// using a printed type name as semantic identity. Its search of the
	// declaring package does match them; see interfaceUseTargets.
	if _, alias := base.(*types.Alias); alias {
		result.searchCandidate = false
	}
	// The gopls index holds only package-level types. A type parameter or a
	// function-local type matches only in the search of the declaring package.
	switch local := types.Unalias(base).(type) {
	case *types.TypeParam:
		result.localOnly = true
	case *types.Named:
		object := local.Obj()
		result.localOnly = object.Pkg() != nil && object.Parent() != nil && object.Parent() != object.Pkg().Scope()
	}
	if named, ok := types.Unalias(base).(*types.Named); ok {
		for parameter := range named.TypeParams().TypeParams() {
			constraint, ok := parameter.Constraint().Underlying().(*types.Interface)
			if !ok || !constraint.Empty() {
				result.refusal = methodConstraintInterface
				break
			}
		}
	}
	if iface, ok := types.Unalias(base).Underlying().(*types.Interface); ok && !iface.IsMethodSet() {
		result.refusal = firstMethodRefusal(result.refusal, methodConstraintInterface)
	}
	b.addReceiverMethods(result, receiver)
	slices.SortFunc(result.methods, func(left, right *methodDescriptor) int { return cmp.Compare(left.id, right.id) })
	return result
}

func (b *methodBuilder) receiverFor(owner types.Object, receiverType types.Type) *receiverMethodSet {
	receiver := b.receivers[owner]
	if receiver == nil {
		receiver = b.newReceiverMethodSet(receiverType)
		if owner != nil {
			b.receivers[owner] = receiver
		}
	}
	return receiver
}

func (b *methodBuilder) receiver(fn *types.Func) *receiverMethodSet {
	return b.receiverFor(receiverOwner(fn), effectiveMethodReceiver(fn))
}

func (b *methodBuilder) namedReceiver(name *types.TypeName) *receiverMethodSet {
	if name == nil {
		return nil
	}
	return b.receiverFor(name, effectiveReceiver(name.Type()))
}

func (b *methodBuilder) interfaceReceiver(iface types.Type) *receiverMethodSet {
	receiver := b.interfaces[iface]
	if receiver == nil {
		receiver = b.newReceiverMethodSet(iface)
		b.interfaces[iface] = receiver
	}
	return receiver
}

func newMethodBuilder(packagePaths map[string]string) methodBuilder {
	return methodBuilder{
		descriptors:  make(map[*types.Func]*methodDescriptor),
		receivers:    make(map[types.Object]*receiverMethodSet),
		members:      make(map[*receiverMethodSet][]*types.Func),
		interfaces:   make(map[types.Type]*receiverMethodSet),
		concrete:     make(map[*types.Func]string),
		used:         make(map[*types.Func]struct{}),
		packagePaths: packagePaths,
	}
}

// concreteReceiver returns the method set of a pointer to declaring, a
// concrete type of another package, with only the methods that required
// names. Native gopls compares the selected instance of a generic type and
// ignores the constraints of its type parameters. An instance without type
// parameters in those methods therefore needs no refusal for them.
func (b *methodBuilder) concreteReceiver(declaring types.Type, required map[string]struct{}) *receiverMethodSet {
	receiver := b.newReceiverMethodSet(effectiveReceiver(declaring))
	receiver.methods = slices.DeleteFunc(receiver.methods, func(method *methodDescriptor) bool {
		_, named := required[method.id]
		return !named
	})
	if !slices.ContainsFunc(receiver.methods, func(method *methodDescriptor) bool { return method.tricky }) {
		receiver.refusal = methodSupported
	}
	return receiver
}

// declaresMethodSet reports whether the type that declares fn has the
// method set of receiver. In the declaring package of a queried method,
// native gopls compares each use by the receiver of its method, never by a
// type parameter or a function-local type that has the method. Such a
// receiver stands for that type only when their method sets are equal; a
// method that it gets from an embedded type with fewer methods is decided by
// that type.
func (b *methodBuilder) declaresMethodSet(fn *types.Func, receiver *receiverMethodSet) bool {
	declaring := effectiveMethodReceiver(fn)
	if types.IsInterface(declaring) != receiver.isInterface {
		return false
	}
	methods := types.NewMethodSet(declaring)
	if methods.Len() != len(receiver.methods) {
		return false
	}
	descriptors := make([]*methodDescriptor, 0, methods.Len())
	for selection := range methods.Methods() {
		method, ok := selection.Obj().(*types.Func)
		if !ok {
			return false
		}
		descriptors = append(descriptors, b.describe(method))
	}
	slices.SortFunc(descriptors, func(left, right *methodDescriptor) int { return cmp.Compare(left.id, right.id) })
	return slices.EqualFunc(descriptors, receiver.methods, func(left, right *methodDescriptor) bool {
		return compareMethodDescriptors(left, right) == 0
	})
}

func (m *methodIndex) record(fn *types.Func, symbol string, builder *methodBuilder) {
	if symbol == "" {
		return
	}
	m.facts = append(m.facts, builder.declared(fn, symbol))
}

// declared returns the fact of fn, a method that the checked package
// declares.
func (b *methodBuilder) declared(fn *types.Func, symbol string) methodFact {
	fn = fn.Origin()
	return methodFact{symbol: symbol, descriptor: b.describe(fn), receiver: b.receiver(fn)}
}

func (m *methodIndex) recordMembership(fn *types.Func, symbol string, receiver *receiverMethodSet, builder *methodBuilder) {
	if symbol == "" || receiver == nil {
		return
	}
	descriptor := builder.describe(fn)
	m.memberships = append(m.memberships, methodFact{
		symbol: symbol, descriptor: descriptor, receiver: receiver,
	})
}

// recordUse records fn, which package self selects, if self cannot offer the
// type that declares it as a candidate: an anonymous interface, or a named
// type that another package declares or that is predeclared. Go gives an
// interface method the interface as its receiver, the named type when there
// is one, and only interfaces declare methods on an interface receiver.
// symbol is the key of the references to fn; it is empty when the index
// cannot name the method.
func (m *methodIndex) recordUse(fn *types.Func, symbol string, self *types.Package, builder *methodBuilder) {
	receiver := fn.Signature().Recv()
	if receiver == nil {
		return
	}
	if _, recorded := builder.used[fn]; recorded {
		return
	}
	var uses *[]methodFact
	declaring := declaringType(fn)
	switch value := declaring.(type) {
	case *types.Interface:
		uses = &m.anonymousUses
	case *types.Named:
		// A named type of this package is one of its memberships.
		if value.Obj().Pkg() == self {
			return
		}
		if !types.IsInterface(value) {
			builder.concrete[fn] = symbol
			return
		}
		uses = &m.externalUses
	default:
		return
	}
	builder.used[fn] = struct{}{}
	*uses = append(*uses, methodFact{
		symbol: symbol, descriptor: builder.describe(fn), receiver: builder.interfaceReceiver(declaring),
	})
}

// declaringType returns the type on which method fn is declared, without an
// alias or a pointer. A selected method of an instantiated type has the
// instance as its receiver.
func declaringType(fn *types.Func) types.Type {
	declaring := types.Unalias(fn.Signature().Recv().Type())
	if pointer, ok := declaring.(*types.Pointer); ok {
		declaring = types.Unalias(pointer.Elem())
	}
	return declaring
}

// recordConcreteUses records the methods in builder.concrete that a query
// can need, once facts holds every method that the package declares. Native
// gopls matches such a use only when it searches the package for an
// interface method that the package itself declares, so a method that
// corresponds to none of them is left out. When one instance of a generic
// type corresponds, every used instance is kept: they share the symbol, and
// concreteUseTargets must see that only some of them correspond.
func (m *methodIndex) recordConcreteUses(builder *methodBuilder) {
	declared := make(map[string][]methodFact)
	required := make(map[string]struct{})
	for _, fact := range m.facts {
		// A query on a refused method never reaches its uses.
		if !fact.receiver.isInterface || firstMethodRefusal(fact.descriptor.refusal, fact.receiver.refusal) != methodSupported {
			continue
		}
		declared[fact.descriptor.id] = append(declared[fact.descriptor.id], fact)
		for _, method := range fact.receiver.methods {
			required[method.id] = struct{}{}
		}
	}
	receivers := make(map[types.Type]*receiverMethodSet)
	instances := make(map[string][]methodFact)
	needed := make(map[string]struct{})
	for fn, symbol := range builder.concrete {
		contracts := declared[methodID(fn, builder.packagePaths)]
		if len(contracts) == 0 {
			continue
		}
		declaring := declaringType(fn)
		receiver := receivers[declaring]
		if receiver == nil {
			receiver = builder.concreteReceiver(declaring, required)
			receivers[declaring] = receiver
		}
		use := methodFact{symbol: symbol, descriptor: builder.describe(fn), receiver: receiver}
		corresponds := slices.ContainsFunc(contracts, func(contract methodFact) bool {
			matched, reason := useCorresponds(contract, use, methodExternalConcreteUse)
			return matched || reason != methodSupported
		})
		switch {
		case symbol != "":
			instances[symbol] = append(instances[symbol], use)
			if corresponds {
				needed[symbol] = struct{}{}
			}
		case corresponds:
			m.concreteUses = append(m.concreteUses, use)
		}
	}
	for symbol := range needed {
		m.concreteUses = append(m.concreteUses, instances[symbol]...)
	}
}

func (m *methodIndex) finish() {
	slices.SortFunc(m.facts, func(left, right methodFact) int { return cmp.Compare(left.symbol, right.symbol) })
	unique := m.facts[:0]
	for _, fact := range m.facts {
		if len(unique) == 0 || unique[len(unique)-1].symbol != fact.symbol {
			unique = append(unique, fact)
		}
	}
	m.facts = unique
	slices.SortFunc(m.memberships, func(left, right methodFact) int {
		return cmp.Or(cmp.Compare(left.descriptor.id, right.descriptor.id),
			cmp.Compare(left.descriptor.fingerprint, right.descriptor.fingerprint),
			cmp.Compare(left.symbol, right.symbol))
	})
	// The uses were collected from a map. Order them by content, and keep
	// one of equal uses, so that equal packages have equal facts.
	for _, uses := range []*[]methodFact{&m.anonymousUses, &m.externalUses, &m.concreteUses} {
		slices.SortFunc(*uses, compareMethodFacts)
		*uses = slices.CompactFunc(*uses, func(left, right methodFact) bool {
			return compareMethodFacts(left, right) == 0
		})
	}
}

func compareMethodFacts(left, right methodFact) int {
	return cmp.Or(compareMethodDescriptors(left.descriptor, right.descriptor),
		cmp.Compare(left.symbol, right.symbol), compareReceiverMethodSets(left.receiver, right.receiver))
}

func compareMethodDescriptors(left, right *methodDescriptor) int {
	return cmp.Or(cmp.Compare(left.id, right.id), cmp.Compare(left.fingerprint, right.fingerprint),
		compareBools(left.tricky, right.tricky), cmp.Compare(left.refusal, right.refusal))
}

func compareReceiverMethodSets(left, right *receiverMethodSet) int {
	if order := slices.CompareFunc(left.methods, right.methods, compareMethodDescriptors); order != 0 {
		return order
	}
	return cmp.Or(compareBools(left.isInterface, right.isInterface),
		compareBools(left.searchCandidate, right.searchCandidate), compareBools(left.localOnly, right.localOnly),
		cmp.Compare(left.refusal, right.refusal))
}

func compareBools(left, right bool) int {
	switch {
	case left == right:
		return 0
	case left:
		return 1
	default:
		return -1
	}
}

func methodDescriptorsMatchWith(matcher *methodfingerprint.Matcher, left, right *methodDescriptor) bool {
	if left.fingerprint == right.fingerprint && !left.tricky && !right.tricky {
		return true
	}
	if !left.tricky && !right.tricky {
		return false
	}
	return matcher.Match(left.parsed(), right.parsed())
}

// exported reports whether the method is exported. The ID of an unexported
// method starts with the path of its package and a dot.
func (d *methodDescriptor) exported() bool {
	return !strings.Contains(d.id, ".")
}

func (d *methodDescriptor) parsed() methodfingerprint.Tree {
	if tree := d.tree.Load(); tree != nil {
		return *tree
	}
	tree := methodfingerprint.Parse(d.fingerprint)
	d.tree.CompareAndSwap(nil, &tree)
	return *d.tree.Load()
}

func (m *methodIndex) method(symbol string) (methodFact, bool) {
	index, ok := slices.BinarySearchFunc(m.facts, symbol, func(fact methodFact, symbol string) int {
		return cmp.Compare(fact.symbol, symbol)
	})
	if !ok {
		return methodFact{}, false
	}
	return m.facts[index], true
}

// candidateMatches is the outcome of a search for candidates in one package.
type candidateMatches struct {
	// symbols holds the methods of the corresponding candidates, in order. It
	// includes the queried method when a candidate has that very method.
	symbols []string
	// refusal says why the index cannot decide a candidate with another
	// method, and undecidedSelected a candidate with the queried method.
	refusal, undecidedSelected methodRefusal
}

// candidates finds the package-level named types that correspond to the
// receiver of selected. It skips the methods that accepts, unless it is nil,
// rejects.
func (m *methodIndex) candidates(selected methodFact, accepts func(string) bool) candidateMatches {
	return m.matches(selected, accepts, false)
}

// localCorresponding must be called only with the facts of the package that
// declares selected, or of its test variant. It returns the methods that
// correspond to selected through a type parameter or a function-local type.
// Native gopls finds their uses only there, so their references count only
// there. The package keeps a membership for such a receiver only when the
// receiver has the method set of the type that declares the method; native
// gopls compares a use by that type. See declaresMethodSet.
func (m *methodIndex) localCorresponding(selected methodFact, accepts func(string) bool) ([]string, methodRefusal) {
	found := m.matches(selected, func(symbol string) bool {
		return symbol != selected.symbol && (accepts == nil || accepts(symbol))
	}, true)
	return found.symbols, found.refusal
}

func (m *methodIndex) matches(selected methodFact, accepts func(string) bool, local bool) candidateMatches {
	at, _ := slices.BinarySearchFunc(m.memberships, selected.descriptor.id, func(fact methodFact, id string) int {
		return cmp.Compare(fact.descriptor.id, id)
	})
	var found candidateMatches
	symbols := make(map[string]struct{})
	for ; at < len(m.memberships) && m.memberships[at].descriptor.id == selected.descriptor.id; at++ {
		candidate := m.memberships[at]
		if !candidate.receiver.searchCandidate || candidate.receiver.localOnly != local || accepts != nil && !accepts(candidate.symbol) {
			continue
		}
		corresponding, reason := selectedMethodsCorrespond(selected, candidate)
		if candidate.symbol == selected.symbol {
			found.undecidedSelected = firstMethodRefusal(found.undecidedSelected, reason)
		} else {
			found.refusal = firstMethodRefusal(found.refusal, reason)
		}
		if corresponding {
			symbols[candidate.symbol] = struct{}{}
		}
	}
	found.symbols = slices.Sorted(maps.Keys(symbols))
	return found
}

// declaredCorresponding must be called with the facts of the package that
// declares selected, or of its test variant. It returns the methods that the
// package declares on its package-level types and that correspond to
// selected, among those that needed accepts.
//
// Native gopls compares a use by the instance that it selects, and the index
// keeps only the generic type. Every instance corresponds when the compared
// methods of the two types differ in nothing but the names of their type
// parameters. Otherwise the query is refused.
func (m *methodIndex) declaredCorresponding(selected methodFact, needed func(string) bool) ([]string, methodRefusal) {
	var symbols []string
	for _, fact := range m.facts {
		if fact.descriptor.id != selected.descriptor.id || fact.symbol == selected.symbol || fact.receiver.localOnly || !needed(fact.symbol) {
			continue
		}
		corresponding, reason := selectedMethodsCorrespond(selected, fact)
		if reason != methodSupported {
			return nil, reason
		}
		if !corresponding {
			continue
		}
		if dependsOnInstance(fact.receiver, selected.receiver) {
			return nil, methodGenericInstanceUse
		}
		symbols = append(symbols, fact.symbol)
	}
	return symbols, methodSupported
}

// dependsOnInstance reports whether a method that both receivers have names
// type parameters in declaring and is not the same in other.
func dependsOnInstance(declaring, other *receiverMethodSet) bool {
	return slices.ContainsFunc(declaring.methods, func(method *methodDescriptor) bool {
		required, found := other.method(method.id)
		return found && method.tricky && method.fingerprint != required.fingerprint
	})
}

func (r *receiverMethodSet) method(id string) (*methodDescriptor, bool) {
	at, found := slices.BinarySearchFunc(r.methods, id, func(method *methodDescriptor, id string) int {
		return cmp.Compare(method.id, id)
	})
	if !found {
		return nil, false
	}
	return r.methods[at], true
}

// interfaceUseTargets must be called with the facts of the package that
// declares selected, or of its test variant. Native gopls searches that
// package for every use of a method whose receiver implements, or is
// implemented by, the receiver of selected. The method may belong to an
// anonymous interface, or to a named interface of another package. No package
// offers the first as a candidate, and only an indexed workspace package
// offers the second. covered holds the methods that some candidate has, and
// counted reports those whose uses in this package count already.
//
// interfaceUseTargets returns the covered methods whose uses here correspond.
// It refuses when a corresponding use is not covered: the index does not
// answer such a query. It also refuses when only some of the instances of a
// generic interface that the package uses correspond, because the references
// of a method do not tell them apart.
//
// In other packages native gopls finds such a use only through a candidate:
// its method-set index holds only the named types of workspace packages.
func (m *methodIndex) interfaceUseTargets(selected methodFact, covered map[string]struct{}, counted func(string) bool) ([]string, methodRefusal) {
	var symbols []string
	for _, uses := range []struct {
		facts   []methodFact
		refusal methodRefusal
	}{{m.anonymousUses, methodAnonymousInterfaceUse}, {m.externalUses, methodExternalInterfaceUse}} {
		found, reason := correspondingUses(uses.facts, selected, counted, uses.refusal)
		if reason != methodSupported {
			return nil, reason
		}
		for _, symbol := range found {
			if _, ok := covered[symbol]; !ok {
				return nil, uses.refusal
			}
		}
		symbols = append(symbols, found...)
	}
	return symbols, methodSupported
}

// concreteUseTargets must be called with the facts of the package that
// declares selected, or of its test variant. It returns the methods of
// concrete types of other packages that the package calls and that
// correspond to selected, without those whose uses count already. Native
// gopls finds these calls only there, so their references count only there.
func (m *methodIndex) concreteUseTargets(selected methodFact, counted func(string) bool) ([]string, methodRefusal) {
	return correspondingUses(m.concreteUses, selected, counted, methodExternalConcreteUse)
}

// correspondingUses returns the methods of uses, which are in method ID
// order, that correspond to selected, without those whose uses count already.
//
// The references of a method do not tell the instances of a generic type
// apart. When only some of the instances that the package uses correspond, or
// when the index cannot name the method, the refusal is unproved.
func correspondingUses(uses []methodFact, selected methodFact, counted func(string) bool, unproved methodRefusal) ([]string, methodRefusal) {
	corresponding := make(map[string]bool)
	at, _ := slices.BinarySearchFunc(uses, selected.descriptor.id, func(fact methodFact, id string) int {
		return cmp.Compare(fact.descriptor.id, id)
	})
	for ; at < len(uses) && uses[at].descriptor.id == selected.descriptor.id; at++ {
		use := uses[at]
		if use.symbol != "" && counted(use.symbol) {
			continue
		}
		matched, reason := useCorresponds(selected, use, unproved)
		if reason != methodSupported {
			return nil, reason
		}
		if previous, seen := corresponding[use.symbol]; seen && previous != matched || matched && use.symbol == "" {
			return nil, unproved
		}
		corresponding[use.symbol] = matched
	}
	maps.DeleteFunc(corresponding, func(_ string, matched bool) bool { return !matched })
	return slices.Sorted(maps.Keys(corresponding)), methodSupported
}

// useCorresponds reports whether use, a method of a type of another package
// or of an anonymous interface, corresponds to selected. The index requires
// one instantiation of the type parameters to satisfy the whole interface, as
// Go does, while native gopls compares each method separately in the package
// it searches. Where the two differ, the refusal is unproved.
func useCorresponds(selected, use methodFact, unproved methodRefusal) (bool, methodRefusal) {
	matched, reason := selectedMethodsCorrespond(selected, use)
	if matched || reason != methodSupported {
		return matched, reason
	}
	if matchesEachMethod(use.receiver, selected.receiver) || matchesEachMethod(selected.receiver, use.receiver) {
		return false, unproved
	}
	return false, methodSupported
}

// matchesEachMethod reports whether receiver has every method of contract,
// an interface, when the type parameters may stand for other types in each
// method.
func matchesEachMethod(receiver, contract *receiverMethodSet) bool {
	return contract.isInterface && !slices.ContainsFunc(contract.methods, func(required *methodDescriptor) bool {
		method, found := receiver.method(required.id)
		return !found || !methodDescriptorsMatchWith(new(methodfingerprint.Matcher), method, required)
	})
}

// methodCounts counts the facts of a method index for Engine.Stats.
type methodCounts struct {
	facts, memberships, anonymousUses, externalUses, concreteUses, receivers, entries int64
}

func (m *methodIndex) counts() methodCounts {
	seen := make(map[*receiverMethodSet]struct{})
	result := methodCounts{facts: int64(len(m.facts)), memberships: int64(len(m.memberships)),
		anonymousUses: int64(len(m.anonymousUses)), externalUses: int64(len(m.externalUses)),
		concreteUses: int64(len(m.concreteUses))}
	for _, list := range m.lists() {
		for _, fact := range list {
			if _, ok := seen[fact.receiver]; !ok {
				seen[fact.receiver] = struct{}{}
				result.entries += int64(len(fact.receiver.methods))
			}
		}
	}
	result.receivers = int64(len(seen))
	return result
}

func (c *methodCounts) add(other methodCounts) {
	c.facts += other.facts
	c.memberships += other.memberships
	c.anonymousUses += other.anonymousUses
	c.externalUses += other.externalUses
	c.concreteUses += other.concreteUses
	c.receivers += other.receivers
	c.entries += other.entries
}

func selectedMethodsCorrespond(left, right methodFact) (bool, methodRefusal) {
	return methodSetsCorrespondWithSelection(left.receiver, right.receiver, left.descriptor, right.descriptor)
}

func methodSetsCorrespondWithSelection(left, right *receiverMethodSet, leftSelected, rightSelected *methodDescriptor) (bool, methodRefusal) {
	leftMatch, leftRefusal := methodSetImplementsWithSelection(left, right, leftSelected, rightSelected)
	rightMatch, rightRefusal := methodSetImplementsWithSelection(right, left, rightSelected, leftSelected)
	if leftMatch || rightMatch {
		return true, methodSupported
	}
	return false, firstMethodRefusal(leftRefusal, rightRefusal)
}

func methodSetImplements(concrete, contract *receiverMethodSet) (bool, methodRefusal) {
	return methodSetImplementsWithSelection(concrete, contract, nil, nil)
}

func methodSetImplementsWithSelection(concrete, contract *receiverMethodSet, concreteSelected, contractSelected *methodDescriptor) (bool, methodRefusal) {
	if concrete == nil || contract == nil || !contract.isInterface {
		return false, methodSupported
	}
	// A definite mismatch rules out correspondence even when another
	// part of the method set cannot be represented in a saved artifact.
	refusal := firstMethodRefusal(concrete.refusal, contract.refusal)
	var matcher methodfingerprint.Matcher
	if concreteSelected != nil && contractSelected != nil {
		reason := firstMethodRefusal(concreteSelected.refusal, contractSelected.refusal)
		if reason == methodSupported && !methodDescriptorsMatchWith(&matcher, concreteSelected, contractSelected) {
			return false, methodSupported
		}
		refusal = firstMethodRefusal(refusal, reason)
	}
	concreteAt := 0
	for _, required := range contract.methods {
		for concreteAt < len(concrete.methods) && concrete.methods[concreteAt].id < required.id {
			concreteAt++
		}
		if concreteAt == len(concrete.methods) || concrete.methods[concreteAt].id != required.id {
			return false, methodSupported
		}
		available := concrete.methods[concreteAt]
		if reason := firstMethodRefusal(available.refusal, required.refusal); reason != methodSupported {
			refusal = firstMethodRefusal(refusal, reason)
			continue
		}
		if !methodDescriptorsMatchWith(&matcher, available, required) {
			return false, methodSupported
		}
	}
	return refusal == methodSupported, refusal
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

func (a *plainFacts) index(fset *token.FileSet, sources []source, info *types.Info, self *types.Package, packagePaths map[string]string) {
	recordSwitchDeclarations(info)
	data := make(map[string][]byte, len(sources))
	for _, src := range sources {
		data[src.name] = src.data
	}
	a.byFile = make(map[string][]occurrence)
	a.defs = make(map[string]Span)
	a.refs = make(map[string][]Span)
	// Release the type objects once this package has been indexed.
	keys := make(map[types.Object]string)
	var encoder objectpath.Encoder
	methods := newMethodBuilder(packagePaths)
	keyFor := func(obj types.Object) string {
		obj = originObject(obj)
		if !supported(obj) {
			return ""
		}
		key, cached := keys[obj]
		if !cached {
			key = symbolWithPackagePaths(fset, &encoder, obj, packagePaths)
			// A local key names a source position. Only the declaring package
			// keys an object that way: an importer sees the position through
			// export data, which may lack the column or predate a moved line
			// that did not change the API, and so not rebuild the importer.
			if obj.Pkg() != self && strings.Contains(key, localSymbol) {
				key = ""
			}
			keys[obj] = key
		}
		return key
	}
	add := func(ident *ast.Ident, key string, declared, includeSite, instantiated bool) (Span, int) {
		// Locations name the physical file and its bytes. Like native gopls,
		// the index ignores //line directives: a directive is a comment in the
		// indexed bytes and never selects another file or position.
		start := fset.PositionFor(ident.Pos(), false)
		end := fset.PositionFor(ident.End(), false)
		location := physicalSpan(start, end, data[start.Filename])
		if includeSite {
			a.byFile[location.File] = append(a.byFile[location.File], occurrence{
				symbol: key, start: start.Offset, end: end.Offset, supported: key != "", instantiated: instantiated,
			})
		}
		if key != "" {
			if declared {
				a.defs[key] = location
			} else {
				a.refs[key] = append(a.refs[key], location)
			}
		}
		return location, start.Offset
	}
	embedded := make(map[*ast.Ident]struct{})
	for _, declared := range []bool{true, false} {
		identifiers := info.Uses
		if declared {
			identifiers = info.Defs
		}
		for ident, obj := range identifiers {
			if !declared {
				if _, handled := embedded[ident]; handled {
					continue
				}
			}
			if declared {
				if field, ok := obj.(*types.Var); ok && field.IsField() && field.Embedded() {
					fieldKey := keyFor(field)
					typeKey := keyFor(info.Uses[ident])
					if fieldKey != "" {
						location, offset := add(ident, fieldKey, true, true, false)
						if typeKey != "" {
							if a.definitionOverrides == nil {
								a.definitionOverrides = make(map[string]map[int]string)
							}
							if a.definitionOverrides[location.File] == nil {
								a.definitionOverrides[location.File] = make(map[int]string)
							}
							a.definitionOverrides[location.File][offset] = typeKey
							add(ident, typeKey, false, false, false)
						}
						embedded[ident] = struct{}{}
						continue
					}
					if typeKey != "" {
						// Preserve the type use when the field itself cannot be named.
						continue
					}
				}
			}
			key := keyFor(obj)
			instantiated := false
			if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
				instantiated = fn != fn.Origin()
			}
			if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
				if declared {
					a.methods.record(fn.Origin(), key, &methods)
				} else {
					a.methods.recordUse(fn, key, self, &methods)
				}
			}
			add(ident, key, declared, true, instantiated)
		}
	}
	typeNames := make(map[*types.TypeName]struct{})
	for _, object := range info.Defs {
		if name, ok := object.(*types.TypeName); ok {
			typeNames[name] = struct{}{}
		}
	}
	receivers := make([]*types.TypeName, 0, len(typeNames))
	for name := range typeNames {
		if name.Pkg() != nil && name.Pos().IsValid() {
			receivers = append(receivers, name)
		}
	}
	slices.SortFunc(receivers, func(left, right *types.TypeName) int {
		return cmp.Or(cmp.Compare(left.Pos(), right.Pos()), cmp.Compare(left.Name(), right.Name()))
	})
	for _, name := range receivers {
		receiver := methods.namedReceiver(name)
		if receiver == nil {
			continue
		}
		for _, method := range methods.members[receiver] {
			if receiver.localOnly && !methods.declaresMethodSet(method, receiver) {
				continue
			}
			a.methods.recordMembership(method, keyFor(method), receiver, &methods)
		}
	}
	a.methods.recordConcreteUses(&methods)
	a.methods.finish()
	for file := range a.byFile {
		slices.SortFunc(a.byFile[file], func(a, b occurrence) int { return cmp.Compare(a.start, b.start) })
	}
}

func physicalSpan(start, end token.Position, body []byte) Span {
	return Span{
		File:        start.Filename,
		StartLine:   start.Line - 1,
		StartColumn: utf16Column(body[start.Offset-start.Column+1 : start.Offset]),
		EndLine:     end.Line - 1,
		EndColumn:   utf16Column(body[end.Offset-end.Column+1 : end.Offset]),
	}
}

func (a *plainFacts) lookup(file string, offset int) (selectedOccurrence, bool) {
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
		return selectedOccurrence{}, false
	}
	selected := selectedOccurrence{occurrence: sites[at]}
	selected.definition = a.definitionOverrides[file][sites[at].start]
	return selected, true
}

func (a *plainFacts) definition(symbol string) (Span, bool) {
	value, ok := a.defs[symbol]
	return value, ok
}

func (a *plainFacts) references(symbol string) []Span {
	return a.refs[symbol]
}

func (a *plainFacts) methodFacts() *methodIndex {
	return &a.methods
}
