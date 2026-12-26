package watch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	slashpath "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/safefs"
)

// PackageListInputs computes digests of what decides the package list of a
// module. It remembers the relevant part of each Go file by content, so the
// digest of another checkout with the same files needs no reads. The zero
// value is ready for use.
type PackageListInputs struct {
	mu    sync.Mutex
	files map[listedFileKey]listedFile
}

const (
	maxListedFiles    = 1 << 16
	maxEmbeddedVisits = 1 << 16
)

type listedFileKey struct {
	content [sha256.Size]byte
	test    bool
}

// A listedFile is what the go command takes from a Go file for a list.
type listedFile struct {
	record   [sha256.Size]byte
	patterns []string // of //go:embed
}

// A PackageListDigest describes a module for [PackageListInputs.Digest].
type PackageListDigest struct {
	Inputs [sha256.Size]byte // what decides the list

	// Embeds is zero if no file has an embed directive. If not, it changes with
	// each file that is created, removed or renamed in the directories that the
	// digest has read for them. An inventory can leave these directories out.
	Embeds [sha256.Size]byte
}

// Digest describes the module at root in a complete inventory. If two modules
// have the same Inputs, the go command finds the same packages for root/...
// with tests in both, with the same files, imports and embedded files, as long
// as the target, the dependencies and the Go SDK are the same, too.
//
// It covers neither directories that the filters exclude nor directories whose
// name begins with a period. The go command does not visit the latter for a
// pattern, but it finds an imported package there. The result is false if the
// inventory cannot decide the list.
func (p *PackageListInputs) Digest(ctx context.Context, options Options, snapshot Snapshot, root string) (digest PackageListDigest, ok bool) {
	if snapshot.GoAliases || !slices.ContainsFunc(options.Roots, func(scope string) bool { return Within(scope, root) }) {
		return digest, false
	}
	outside, ok := outsideModule(snapshot, root)
	if !ok {
		return digest, false
	}
	module := listedModule{ctx: ctx, options: options, snapshot: snapshot, root: root}
	defer func() {
		if module.close() != nil {
			digest, ok = PackageListDigest{}, false
		}
	}()
	var records []string
	for path, entry := range snapshot.Entries {
		if !Within(root, path) || !GoInputName(filepath.Base(path)) || entry.Mode.IsDir() || outside(filepath.Dir(path)) {
			continue
		}
		if ctx.Err() != nil || !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || entry.NotRead() {
			return digest, false
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return digest, false
		}
		name = filepath.ToSlash(name)
		if slashpath.Ext(name) != ".go" {
			records = append(records, fmt.Sprintf("%q %x\n", name, entry.Digest))
			continue
		}
		file, err := p.file(&module, path, entry)
		if err != nil {
			return digest, false
		}
		records = append(records, fmt.Sprintf("%q %x\n", name, file.record))
		if len(file.patterns) != 0 {
			embedded, err := module.embedded(slashpath.Dir(name), file.patterns)
			if err != nil {
				return digest, false
			}
			records = append(records, fmt.Sprintf("%q %q %q\n", name, file.patterns, embedded))
		}
	}
	digest.Inputs = sumRecords(records)
	if len(module.directories) != 0 {
		digest.Embeds = sumRecords(module.directories)
	}
	return digest, true
}

func sumRecords(records []string) (sum [sha256.Size]byte) {
	slices.Sort(records)
	hash := sha256.New()
	for _, record := range records {
		hash.Write([]byte(record))
	}
	hash.Sum(sum[:0])
	return sum
}

// outsideModule returns a function that reports whether a directory below root
// is hidden or belongs to a nested module. It fails if a directory without a
// listing can have packages of this module.
func outsideModule(snapshot Snapshot, root string) (func(directory string) bool, bool) {
	known := map[string]bool{root: false}
	for path, entry := range snapshot.Entries {
		if entry.Mode.IsRegular() && filepath.Base(path) == "go.mod" && filepath.Dir(path) != root {
			known[filepath.Dir(path)] = true
		}
	}
	var outside func(string) bool
	outside = func(directory string) bool {
		result, ok := known[directory]
		if !ok {
			result = hiddenDirectory(directory) || outside(filepath.Dir(directory))
			known[directory] = result
		}
		return result
	}
	for _, directory := range snapshot.notListed {
		if !Within(root, directory) || outside(directory) {
			continue
		}
		info, err := os.Lstat(filepath.Join(directory, "go.mod"))
		if err != nil || !info.Mode().IsRegular() {
			return nil, false
		}
	}
	return outside, true
}

func (p *PackageListInputs) file(module *listedModule, path string, entry Fingerprint) (listedFile, error) {
	key := listedFileKey{content: entry.Digest, test: strings.HasSuffix(path, "_test.go")}
	p.mu.Lock()
	file, ok := p.files[key]
	p.mu.Unlock()
	if ok {
		return file, nil
	}
	data, err := module.read(path)
	if err != nil {
		return listedFile{}, err
	}
	file = listFile(data, key)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.files == nil || len(p.files) >= maxListedFiles {
		p.files = make(map[listedFileKey]listedFile)
	}
	p.files[key] = file
	return file, nil
}

// listFile finds what a list has from a file. If that is not clear, the whole
// content counts.
func listFile(data []byte, key listedFileKey) listedFile {
	file := listedFile{record: sha256.Sum256(fmt.Appendf(nil, "content %x", key.content))}
	patterns, ok := embedPatterns(data)
	file.patterns = patterns
	if !ok {
		return file
	}
	header, ok := proveGoHeader(data, true)
	if !ok {
		return file
	}
	testMain := false
	if key.test {
		if testMain, ok = ordinaryTests(data); !ok {
			return file
		}
	}
	file.record = sha256.Sum256(fmt.Appendf(nil, "header %x %t", header, testMain))
	return file
}

// ordinaryTests reports whether the go command can make a test binary from a
// file, and whether the file has the TestMain function for it, which adds an
// import. A syntax error or a test with a wrong signature is an error in the
// list.
func ordinaryTests(data []byte) (testMain, ok bool) {
	file, err := parser.ParseFile(token.NewFileSet(), "", data, parser.SkipObjectResolution)
	if err != nil {
		return false, false
	}
	for _, declaration := range file.Decls {
		function, isFunction := declaration.(*ast.FuncDecl)
		if !isFunction || function.Recv != nil {
			continue
		}
		name := function.Name.Name
		for _, kind := range []struct{ prefix, parameter string }{{"Test", "T"}, {"Benchmark", "B"}, {"Fuzz", "F"}} {
			if !testName(name, kind.prefix) || testFunction(function, kind.parameter) {
				continue
			}
			if name != "TestMain" || !testFunction(function, "M") {
				return false, false
			}
			if testMain {
				return false, false // The list has an error for the second one.
			}
			testMain = true
		}
	}
	return testMain, true
}

func testName(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	first, _ := utf8.DecodeRuneInString(rest)
	return ok && (rest == "" || !unicode.IsLower(first))
}

func testFunction(function *ast.FuncDecl, parameter string) bool {
	signature := function.Type
	if signature.Results.NumFields() != 0 || signature.TypeParams.NumFields() != 0 ||
		len(signature.Params.List) != 1 || len(signature.Params.List[0].Names) > 1 {
		return false
	}
	pointer, ok := signature.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch element := pointer.X.(type) {
	case *ast.Ident:
		return element.Name == parameter
	case *ast.SelectorExpr:
		return element.Sel.Name == parameter
	}
	return false
}

// A listedModule reads the module of one digest.
type listedModule struct {
	ctx      context.Context
	options  Options
	snapshot Snapshot
	root     string
	sources  *selectedSourceReader
	names    *os.Root
	visits   int

	directories []string // with embedded files, and when they changed
}

func (m *listedModule) read(path string) ([]byte, error) {
	if m.sources == nil {
		sources, err := openSelectedSources(m.ctx, m.options, m.snapshot)
		if err != nil {
			return nil, err
		}
		m.sources = sources
	}
	return savedGoSource(m.ctx, m.snapshot, m.sources, path, m.options.MaxBytes)
}

// embedded returns the names that the patterns in a package directory select.
// It lists the directories itself, because the inventory can leave out a
// directory that is embedded.
func (m *listedModule) embedded(directory string, patterns []string) (names []string, err error) {
	if m.names == nil {
		if m.names, err = safefs.OpenRoot(m.root); err != nil {
			return nil, err
		}
	}
	err = fs.WalkDir(m.names.FS(), directory, func(path string, entry fs.DirEntry, err error) error {
		if m.visits++; m.visits > maxEmbeddedVisits {
			err = errors.New("too many files in directories with embedded files")
		}
		if err = errors.Join(err, m.ctx.Err()); err != nil {
			return err
		}
		if path != directory {
			relative := path
			if directory != "." {
				relative = strings.TrimPrefix(path, directory+"/")
			}
			// The go command embeds nothing from another module.
			if strings.EqualFold(entry.Name(), "go.mod") ||
				slices.ContainsFunc(patterns, func(pattern string) bool { return embedSelects(pattern, relative) }) {
				names = append(names, entry.Type().String()+" "+relative)
			}
			if entry.IsDir() && (entry.Name() == ".git" ||
				!slices.ContainsFunc(patterns, func(pattern string) bool { return embedReaches(pattern, relative) })) {
				return fs.SkipDir
			}
		}
		if !entry.IsDir() {
			return nil
		}
		// The entry can have an older time on Windows.
		info, err := m.names.Lstat(filepath.FromSlash(path))
		if err == nil {
			m.directories = append(m.directories, fmt.Sprintf("%q %d\n", path, info.ModTime().UnixNano()))
		}
		return err
	})
	return names, err
}

func (m *listedModule) close() (err error) {
	if m.sources != nil {
		err = m.sources.close()
	}
	if m.names != nil {
		err = errors.Join(err, m.names.Close())
	}
	return err
}
