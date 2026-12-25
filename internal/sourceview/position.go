package sourceview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxWholeLines = 150 // A longer declaration is shown only around its lines.
	contextLines  = 40  // on each side of the lines
)

// positionForm is a place in the output of a compiler, a test or a linter, such
// as cli.go:133 or cli.go:133:12, or a range such as cli.go:120-160.
var positionForm = regexp.MustCompile(`^(.*[^/\\]\.go):([1-9][0-9]{0,8})(?:[-,]([1-9][0-9]{0,8})|:[0-9]+)?:?$`)

// Position is a range of lines in a file.
type Position struct {
	File        string
	First, Last int
}

// ParsePosition reports whether an argument in place of a name is a position.
func ParsePosition(argument string) (Position, bool) {
	match := positionForm.FindStringSubmatch(argument)
	if match == nil {
		return Position{}, false
	}
	first, err := strconv.Atoi(match[2])
	if err != nil {
		return Position{}, false
	}
	last := first
	if match[3] != "" {
		if last, err = strconv.Atoi(match[3]); err != nil || last < first {
			return Position{}, false
		}
	}
	return Position{File: match[1], First: first, Last: last}, true
}

// Positions returns the positions of a call, or nil if it names anything else.
func Positions(symbols []string) []Position {
	var positions []Position
	for _, symbol := range symbols {
		position, ok := ParsePosition(symbol)
		if !ok {
			return nil
		}
		positions = append(positions, position)
	}
	return positions
}

// Declared is the name of a declaration as the Go tools take it.
type Declared struct {
	File, Name string
	Function   bool // or a method, but not one of an interface
}

// at shows the declarations at the positions. The saved files have the whole
// answer, so it does not matter whether the project is loaded.
func (v *View) at(ctx context.Context, positions []Position) (Answer, error) {
	files := make(map[string]*sourceFile) // by the path in the call
	broken := make(map[string]string)
	for _, position := range positions {
		name := position.File
		if files[name] != nil || broken[name] != "" {
			continue
		}
		path, problem, err := v.named(ctx, name)
		if err == nil && problem == "" {
			files[name], problem, err = v.readFile(ctx, path)
		}
		if err != nil {
			return Answer{}, err
		}
		broken[name] = problem
	}
	out := newSourceText(v)
	out.text.WriteString(v.relativePaths() + "\n\n")
	answer := Answer{Failed: true}
	for _, position := range positions {
		file := files[position.File]
		if file == nil {
			out.text.WriteString(broken[position.File] + "\n")
			continue
		}
		found := file.declaredAt(position)
		if len(found) == 0 {
			out.text.WriteString(v.between(file, position))
			continue
		}
		answer.Failed = false
		note := ""
		if !v.selected(file.path, file.content) {
			note = ", not in the build for " + v.Build.GOOS + "/" + v.Build.GOARCH
		}
		for _, declaration := range found {
			if declaration.name != "" {
				answer.Declared = append(answer.Declared, Declared{File: file.path, Name: declaration.name, Function: declaration.function})
			}
			out.lines(file, declaration, position, note)
		}
	}
	answer.Text = out.text.String()
	return answer, ctx.Err()
}

// maxNamedAlike limits the list of the files with the same name.
const maxNamedAlike = 10

// named returns the path of a file or a directory. A test and a panic name a
// file without its directory, and so does a compiler that runs in another one.
// Without a clear answer, it returns what is wrong with the name.
func (v *View) named(ctx context.Context, name string) (path, problem string, err error) {
	path = v.path(name)
	local := filepath.Clean(filepath.FromSlash(name))
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) || filepath.IsAbs(local) || strings.HasPrefix(name, "file:") || filepath.Ext(local) != ".go" {
		return path, "", nil
	}
	tree, err := v.files(ctx)
	if err != nil {
		return "", "", err
	}
	var alike []string
	for _, file := range tree.Files {
		if strings.HasSuffix(file.Path, string(filepath.Separator)+local) {
			alike = append(alike, file.Path)
		}
	}
	if err := tree.Close(); err != nil {
		return "", "", err
	}
	switch len(alike) {
	case 0:
		return path, "", nil
	case 1:
		return alike[0], "", nil
	}
	problem = fmt.Sprintf("%d files are named `%s`. Name one of them with its directory:\n", len(alike), name)
	for i, file := range alike {
		if i == maxNamedAlike {
			problem += fmt.Sprintf("\tand %d more\n", len(alike)-i)
			break
		}
		problem += "\t" + v.short(file) + "\n"
	}
	return "", problem, nil
}

// readFile parses one file of the project. Without a file, it returns what is
// wrong with the path.
func (v *View) readFile(ctx context.Context, path string) (*sourceFile, string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Sprintf("`%s` does not exist.\n", path), nil
	}
	tree, err := watch.ListPackageFiles(ctx, v.options(), filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	found := &sources{GoTree: tree}
	found.Files = slices.DeleteFunc(found.Files, func(file watch.GoFile) bool { return file.Path != path })
	if len(found.Files) == 0 {
		return nil, noPackageFile(path), found.Close()
	}
	var mu sync.Mutex
	var file *sourceFile
	err = found.each(ctx, func(_ watch.GoFile, content []byte) {
		mu.Lock()
		file = parse(path, content)
		mu.Unlock()
	})
	if err := errors.Join(err, found.Close()); err != nil {
		return nil, "", err
	}
	if file == nil {
		return nil, fmt.Sprintf("goplsd cannot read `%s`.\n", path), nil
	}
	return file, "", nil
}

// declaration is one at the lines that a call asks for.
type declaration struct {
	name        string // empty for an import
	first, last int    // with the comment
	head        string // the first line of the code
	function    bool
}

// declaredAt returns the declarations that share a line with the position.
func (f *sourceFile) declaredAt(position Position) []declaration {
	var found []declaration
	for _, decl := range f.syntax.Decls {
		if f.line(declarationStart(decl)) > position.Last || f.line(decl.End()) < position.First {
			continue
		}
		_, function := decl.(*ast.FuncDecl)
		type part struct{ at, from, to token.Pos }
		at := []part{{decl.Pos(), declarationStart(decl), decl.End()}}
		if group, ok := decl.(*ast.GenDecl); ok && group.Lparen.IsValid() {
			var specs []part
			for _, spec := range group.Specs {
				if f.line(specStart(spec)) <= position.Last && f.line(spec.End()) >= position.First {
					specs = append(specs, part{spec.Pos(), specStart(spec), spec.End()})
				}
			}
			if len(specs) != 0 { // Otherwise, the position is a comment or a parenthesis.
				at = specs
			}
		}
		for _, p := range at {
			// The code can be the whole group, and the name is that of the member.
			from, to := f.around(p.at)
			next := declaration{name: f.nameIn(p.from, p.to, position), first: f.line(from), last: f.line(to), head: f.oneLine(p.at, f.endOfLine(p.at)), function: function}
			if last := len(found) - 1; last < 0 || found[last].first != next.first || found[last].name != next.name {
				found = append(found, next)
			}
		}
	}
	return found
}

// nameIn returns the name of the declaration between two positions, or the
// field or method of a type if the call asks for its line.
func (f *sourceFile) nameIn(from, to token.Pos, position Position) string {
	name, line := "", 0
	for _, declared := range symbols(f.syntax) {
		if declared.at < from || declared.at > to {
			continue
		}
		// The first one on a line contains the others there.
		if at := f.line(declared.at); name == "" || at == position.First && at != line {
			name, line = declared.name, at
		}
	}
	return name
}

func (f *sourceFile) endOfLine(at token.Pos) token.Pos {
	offset := f.set.Position(at).Offset
	if offset < 0 || offset >= len(f.content) {
		return at
	}
	if length := bytes.IndexByte(f.content[offset:], '\n'); length >= 0 {
		return at + token.Pos(length)
	}
	return at + token.Pos(len(f.content)-offset)
}

// lines writes a declaration, or the part of a long one around the position.
func (s *sourceText) lines(file *sourceFile, declaration declaration, position Position, note string) {
	first, last := declaration.first, declaration.last
	if last-first >= maxWholeLines {
		first = max(first, position.First-contextLines)
		last = min(last, position.Last+contextLines)
		if last-first >= maxSourceLines {
			last = first + maxSourceLines - 1
		}
		if first != declaration.first || last != declaration.last {
			note += fmt.Sprintf(", a part of the lines %d-%d: %s", declaration.first, declaration.last, declaration.head)
		}
	}
	where := s.view.position(file.path, first)
	if last > first {
		where += fmt.Sprintf("-%d", last)
	}
	if s.shown[where] {
		return
	}
	s.shown[where] = true
	content := slices.Collect(bytes.Lines(file.content))
	if first < 1 || first > len(content) {
		return // The file has syntax errors.
	}
	code := bytes.Join(content[first-1:min(last, len(content))], nil)
	if !bytes.HasSuffix(code, []byte("\n")) {
		code = append(code, '\n')
	}
	block := fmt.Sprintf("%s%s\n```go\n%s```\n", where, note, code)
	if !s.fits(block) {
		block = fmt.Sprintf("%s%s\nLeft out, because the answer is long. Ask for it in another call.\n", where, note)
	}
	s.text.WriteString(block + "\n")
}

// between explains a position without a declaration.
func (v *View) between(file *sourceFile, position Position) string {
	var before, after string
	for _, decl := range file.syntax.Decls {
		start, text := declarationStart(decl), file.oneLine(decl.Pos(), file.endOfLine(decl.Pos()))
		entry := fmt.Sprintf("\t%d %s\n", file.line(start), text)
		if file.line(start) > position.Last {
			after = entry
			break
		}
		before = entry
	}
	where := v.position(file.path, position.First)
	if lines := bytes.Count(file.content, []byte("\n")) + 1; position.First > lines {
		return fmt.Sprintf("%s is after the end of the file, which has %d lines.\n\n", where, lines)
	}
	if before == "" && after == "" {
		return where + " has no declaration, and neither has the file.\n\n"
	}
	return strings.TrimRight(where+" has no declaration. The closest ones:\n"+before+after, "\n") + "\n\n"
}
