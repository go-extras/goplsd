// Package sourceview answers a few questions about a Go workspace from the
// text of its source files. It has no type information, so its answers are
// always partial. goplsd uses them until a project is loaded.
package sourceview

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// ErrNoAnswer reports a question that needs the loaded project, for example
// one about a package that is not in the workspace.
var ErrNoAnswer = errors.New("the source files do not answer this question")

// Module is a main module of the workspace.
type Module struct {
	Path      string
	Directory string
	GoMod     string
}

// View selects the source of one build.
type View struct {
	Root          string
	WorkspaceFile string // The go.work file, if any.
	Modules       []Module
	Build         build.Context // Only the target, tags and releases are used.
	Filters       []string
	ExcludedRoots []string
	MaxFiles      int
	// Served returns those of the other modules of the checkout that a call can
	// select with dir. Without it, a call can select all of them.
	Served func(ctx context.Context, modules []string) []string

	filterRoot string // The directory of Filters, if it is not Root.
}

// Answer is a partial answer. CanMiss names what the complete answer can
// contain in addition. It is a fixed text without any content of the project.
type Answer struct {
	Text    string
	CanMiss string // empty for a complete answer
	Failed  bool   // Text tells what is wrong with the call.
	// Declared has the declarations at the positions that a call names.
	Declared []Declared
	File     string // whose declarations the answer lists, as an absolute path
}

type question func(*View, context.Context, json.RawMessage) (Answer, error)

var questions = map[string]question{
	"go_workspace":         (*View).workspace,
	"go_search":            (*View).search,
	"go_package_api":       (*View).packageAPI,
	"go_file_context":      (*View).fileContext,
	"go_symbol_source":     (*View).source,
	"go_symbol_references": (*View).references,
	"go_call_hierarchy":    (*View).calls,
}

// Tools returns the names of the Go tools with a useful partial answer. An
// incomplete list of diagnostics would mislead its reader, and an edit must
// never depend on one. For references, an agent that gets no answer searches
// the text instead, which knows less than an answer by name.
func Tools() []string {
	names := make([]string, 0, len(questions))
	for name := range questions {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Call answers one tool call.
func (v *View) Call(ctx context.Context, tool string, arguments json.RawMessage) (Answer, error) {
	switch tool {
	case PackageFile:
		return v.fileOfPackage(ctx, arguments)
	case ReadAhead:
		return Answer{}, v.readAhead(ctx)
	}
	ask := questions[tool]
	if ask == nil {
		return Answer{}, ErrNoAnswer
	}
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	answer, err := ask(v, ctx, arguments)
	said := Outcome{Texts: []string{answer.Text}}
	switch {
	case err != nil:
	case tool == "go_workspace":
		answer.Text += v.otherModules(ctx, missing{})
	case said.unknown():
		var params callArguments
		if json.Unmarshal(arguments, &params) == nil {
			params.resolve(v)
			answer.Text += v.otherModules(ctx, v.withImports(ctx, missingIn(tool, params, said), params))
		}
	}
	return answer, err
}

// sources are the Go files of the workspace during one call.
type sources struct {
	*watch.GoTree
	unread atomic.Bool
	large  map[string]bool // directories of packages above maxPackageBytes

	// The questions of a request share the contents, see WithReading.
	reading  *reading
	contents map[string]*sharedFile
	reverse  bool // Traverse from the end without reordering the shared slice.
}

// read returns false for a file that cannot be read. A file that disappears or
// changes during the read is left out without a remark: the reader asked for
// the current state, not for a snapshot.
func (s *sources) read(ctx context.Context, file watch.GoFile) ([]byte, bool) {
	var content []byte
	var err error
	if shared := s.contents[file.Path]; shared != nil {
		content, err = s.reading.read(ctx, shared, file)
	} else {
		content, err = file.Read(ctx)
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, safefs.ErrChanged) {
		s.unread.Store(true)
	}
	return content, err == nil
}

// imports returns those of a file. No file has none.
func (s *sources) imports(ctx context.Context, name string) imports {
	if name == "" {
		return imports{}
	}
	if i := slices.IndexFunc(s.Files, func(file watch.GoFile) bool { return file.Path == name }); i >= 0 {
		if content, ok := s.read(ctx, s.Files[i]); ok {
			if file := parse(name, content); file != nil {
				return importsOf(file)
			}
		}
	}
	return imports{unknown: true}
}

// canMiss completes the text for Answer.CanMiss.
func (s *sources) canMiss(text string) string {
	if s.unread.Load() {
		text += ", and everything in files that goplsd cannot read or that are larger than 16 MiB"
	}
	if len(s.large) != 0 {
		text += ", and packages with more than 64 MiB of source files"
	}
	return text
}

func (v *View) files(ctx context.Context) (*sources, error) {
	if reading := readingOf(ctx); reading != nil {
		return reading.files(ctx, v.options())
	}
	return listFiles(ctx, v.options())
}

func listFiles(ctx context.Context, options watch.Options) (*sources, error) {
	tree, err := watch.ListGoFiles(ctx, options)
	return &sources{GoTree: tree, large: make(map[string]bool)}, err
}

func (v *View) options() watch.Options {
	options := watch.Options{FilterRoot: cmp.Or(v.filterRoot, v.Root), Filters: v.Filters, ExcludedRoots: v.ExcludedRoots, MaxFiles: v.MaxFiles}
	for _, module := range v.Modules {
		options.Roots = append(options.Roots, module.Directory)
	}
	return options
}

// importPath returns the path of the package in a directory of the workspace.
func (v *View) importPath(directory string) (string, bool) {
	module, ok := v.module(directory)
	if !ok {
		return "", false
	}
	relative, err := filepath.Rel(module.Directory, directory)
	if err != nil {
		return "", false
	}
	return path.Join(module.Path, filepath.ToSlash(relative)), true
}

// argument returns the directory that an argument in place of an import path
// names, such as "./store".
func (v *View) argument(value string) string {
	return v.path(filepath.FromSlash(value))
}

// path returns the path that an argument names, without symbolic links, like
// the paths of the workspace.
func (v *View) path(value string) string {
	named := filepath.Clean(watch.ArgumentPath(v.Root, value))
	if canonical, err := project.CanonicalPath(named); err == nil {
		return canonical
	}
	return named
}

// relativePaths explains the paths from short and position.
func (v *View) relativePaths() string {
	return "Paths are relative to " + filepath.ToSlash(v.Root)
}

func (v *View) short(file string) string {
	if relative, err := filepath.Rel(v.Root, file); err == nil && filepath.IsLocal(relative) {
		file = relative
	}
	return filepath.ToSlash(file)
}

func (v *View) position(file string, line int) string {
	return fmt.Sprintf("%s:%d", v.short(file), line)
}

// module returns the innermost module of the workspace around a directory.
func (v *View) module(directory string) (Module, bool) {
	best := -1
	for i, module := range v.Modules {
		if watch.Within(module.Directory, directory) && (best < 0 || len(module.Directory) > len(v.Modules[best].Directory)) {
			best = i
		}
	}
	if best < 0 {
		return Module{}, false
	}
	return v.Modules[best], true
}

// selected reports whether the build selects a file, by its name, its
// constraints and its use of cgo.
func (v *View) selected(file string, content []byte) bool {
	target := v.Build
	target.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(content)), nil }
	match, err := target.MatchFile(filepath.Dir(file), filepath.Base(file))
	return err == nil && match && (target.CgoEnabled || !importsC(file, content))
}

func importsC(file string, content []byte) bool {
	if !bytes.Contains(content, []byte(`"C"`)) {
		return false
	}
	syntax := parseSyntax(token.NewFileSet(), file, content, parser.ImportsOnly)
	return syntax != nil && slices.ContainsFunc(syntax.Imports, func(spec *ast.ImportSpec) bool { return spec.Path.Value == `"C"` })
}

// each reads the files in parallel.
func (s *sources) each(ctx context.Context, visit func(watch.GoFile, []byte)) error {
	// The project is loading at the same time and needs the other half.
	workers := min(max(1, runtime.GOMAXPROCS(0)/2), 8)
	next := make(chan watch.GoFile)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for file := range next {
				if content, ok := s.read(ctx, file); ok {
					visit(file, content)
				}
			}
		})
	}
	for i := range s.Files {
		if s.reverse {
			i = len(s.Files) - 1 - i
		}
		select {
		case next <- s.Files[i]:
			continue
		case <-ctx.Done():
		}
		break
	}
	close(next)
	group.Wait()
	return ctx.Err()
}

func isTest(file string) bool { return strings.HasSuffix(file, "_test.go") }
