package sourceview

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxOutline      = 400      // declarations in an answer
	maxOutlineBytes = 40 << 10 // of their text
	maxOutlineLine  = 200      // bytes of a declaration
	maxOutlineNames = 10       // of a group of constants or variables
	maxOutlineFiles = 100      // that are only counted, or directories
)

// fileOutline has a line for each declaration of a file.
type fileOutline struct {
	path   string
	title  string
	lines  []string
	starts []int // the first line of each declaration in the file
	broken bool  // The file has syntax errors.
}

// outline lists the declarations of a file, or of all files of the package in a
// directory. It needs no types, so the answer is complete.
func (v *View) outline(ctx context.Context, path string) (Answer, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Answer{Text: fmt.Sprintf("`%s` does not exist.\n", path), Failed: true}, nil
	case err != nil:
		return Answer{Text: fmt.Sprintf("goplsd cannot read `%s`.\n", path), Failed: true}, nil
	}
	directory := path
	if !info.IsDir() {
		directory = filepath.Dir(path)
	}
	tree, err := watch.ListPackageFiles(ctx, v.options(), directory)
	if err != nil {
		return Answer{}, err
	}
	found := &sources{GoTree: tree}
	if !info.IsDir() {
		found.Files = slices.DeleteFunc(found.Files, func(file watch.GoFile) bool { return file.Path != path })
	}
	var mu sync.Mutex
	var outlines []fileOutline
	err = found.each(ctx, func(file watch.GoFile, content []byte) {
		if outline := v.fileOutline(ctx, file.Path, content); outline.title != "" {
			mu.Lock()
			outlines = append(outlines, outline)
			mu.Unlock()
		}
	})
	if err := errors.Join(err, found.Close()); err != nil {
		return Answer{}, err
	}
	slices.SortFunc(outlines, func(a, b fileOutline) int {
		if order := testOrder(a.path) - testOrder(b.path); order != 0 {
			return order
		}
		return strings.Compare(a.path, b.path)
	})
	if len(outlines) == 0 {
		return v.noOutline(ctx, path, info.IsDir(), len(found.Files) != 0)
	}
	text := v.relativePaths() + "\n\n" + writeOutlines(outlines)
	if unread := len(found.Files) - len(outlines); unread != 0 {
		text += fmt.Sprintf("goplsd could not read %d more Go files here.\n", unread)
	}
	return Answer{Text: text}, nil
}

// noOutline explains why there are no declarations. An agent that explores a
// project often names a directory above the packages.
func (v *View) noOutline(ctx context.Context, path string, directory, unread bool) (Answer, error) {
	if unread {
		return Answer{Text: fmt.Sprintf("goplsd cannot read the Go files of `%s`.\n", path), Failed: true}, nil
	}
	if !directory {
		text := noPackageFile(path)
		if filepath.Ext(path) != ".go" {
			text = notGoFile(path)
		}
		return Answer{Text: text, Failed: true}, nil
	}
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	var below []string
	for _, file := range tree.Files {
		if watch.Within(path, file.Path) {
			below = append(below, v.short(filepath.Dir(file.Path)))
		}
	}
	if err := tree.Close(); err != nil {
		return Answer{}, err
	}
	if len(below) == 0 {
		return Answer{Text: noPackageFile(path), Failed: true}, nil
	}
	slices.Sort(below)
	return Answer{Text: fmt.Sprintf("`%s` has no Go files itself. These directories below it have some. %s\n", path, v.relativePaths()) + indented(slices.Compact(below))}, nil
}

func (v *View) fileOutline(ctx context.Context, path string, content []byte) fileOutline {
	set := token.NewFileSet()
	syntax, err := parser.ParseFile(set, path, content, parser.ParseComments|parser.SkipObjectResolution)
	if syntax == nil || syntax.Name == nil || syntax.Name.Name == "" {
		return fileOutline{path: path, title: v.short(path) + " has no package clause", broken: true}
	}
	file := &sourceFile{path: path, content: content, set: set, syntax: syntax}
	result := fileOutline{path: path, title: fmt.Sprintf("%s (package %s)", v.short(path), syntax.Name.Name), broken: err != nil}
	if !v.selected(path, content) {
		result.title += ", not in the build for " + v.Build.GOOS + "/" + v.Build.GOARCH
		if out, err := v.explain(ctx, path, content); err == nil && out.setting != "" {
			result.title += ", selected with " + out.setting
		}
	}
	add := func(from, to token.Pos, text string) {
		first, last := file.line(from), file.line(to)
		position := fmt.Sprintf("%d", first)
		if last > first {
			position += fmt.Sprintf("-%d", last)
		}
		result.lines = append(result.lines, "\t"+position+" "+text+"\n")
		result.starts = append(result.starts, first)
	}
	for _, decl := range syntax.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			to := decl.End()
			if decl.Body != nil {
				to = decl.Body.Lbrace
			}
			add(declarationStart(decl), decl.End(), file.oneLine(decl.Pos(), to))
		case *ast.GenDecl:
			file.groupOutline(decl, add)
		}
	}
	return result
}

// groupOutline adds each type of a declaration, and all of its constants or
// variables in one line.
func (f *sourceFile) groupOutline(decl *ast.GenDecl, add func(from, to token.Pos, text string)) {
	var names []string
	for _, spec := range decl.Specs {
		switch spec := spec.(type) {
		case *ast.TypeSpec:
			from, to := declarationStart(decl), decl.End()
			if decl.Lparen.IsValid() {
				from, to = specStart(spec), spec.End()
			}
			add(from, to, "type "+f.oneLine(spec.Pos(), typeHead(spec)))
		case *ast.ValueSpec:
			for _, name := range spec.Names {
				if name.Name != "_" {
					names = append(names, name.Name)
				}
			}
		}
	}
	if len(names) == 0 {
		return
	}
	text := decl.Tok.String() + " " + strings.Join(names[:min(len(names), maxOutlineNames)], ", ")
	if len(names) > maxOutlineNames {
		text += fmt.Sprintf(" and %d more", len(names)-maxOutlineNames)
	}
	if len(decl.Specs) == 1 {
		text = f.oneLine(decl.Pos(), decl.End())
	}
	add(declarationStart(decl), decl.End(), text)
}

// typeHead returns the end of the part of a type that an outline shows. The
// fields and methods in it are left out.
func typeHead(spec *ast.TypeSpec) token.Pos {
	switch typ := spec.Type.(type) {
	case *ast.StructType:
		return typ.Struct + token.Pos(len("struct"))
	case *ast.InterfaceType:
		return typ.Interface + token.Pos(len("interface"))
	}
	return spec.End()
}

var joinedLines = strings.NewReplacer("( ", "(", ", )", ")", " )", ")", "[ ", "[", ", ]", "]")

// oneLine returns the source between two positions in one line. A long one is
// cut.
func (f *sourceFile) oneLine(from, to token.Pos) string {
	source := f.text(from, to)
	text := strings.Join(strings.Fields(source), " ")
	if strings.Contains(source, "\n") {
		text = joinedLines.Replace(text)
	}
	if len(text) > maxOutlineLine {
		text = strings.ToValidUTF8(text[:maxOutlineLine], "") + "..."
	}
	return text
}

// writeOutlines writes the files up to the limits, and counts the declarations
// of the others. A caller can ask for one of them.
func writeOutlines(outlines []fileOutline) string {
	var text strings.Builder
	var counted []string
	left, size := maxOutline, maxOutlineBytes
	for i, outline := range outlines {
		length := len(outline.title)
		for _, line := range outline.lines {
			length += len(line)
		}
		if i > 0 && (len(outline.lines) > left || length > size) {
			counted = append(counted, fmt.Sprintf("%s: %s", outline.title, declarationCount(len(outline.lines), "")))
			left = 0 // Keep the order of the files.
			continue
		}
		if i > 0 {
			text.WriteString("\n")
		}
		text.WriteString(outline.title + "\n")
		size -= len(outline.title)
		for n, line := range outline.lines {
			if left == 0 || len(line) > size {
				fmt.Fprintf(&text, "\t... and %s from line %d on\n", declarationCount(len(outline.lines)-n, "more "), outline.starts[n])
				left = 0
				break
			}
			text.WriteString(line)
			left--
			size -= len(line)
		}
		if outline.broken {
			text.WriteString("\tThe file has syntax errors, so declarations can be missing.\n")
		}
	}
	if len(counted) != 0 {
		text.WriteString("\nThe answer is long, so these files are only counted. Ask for one of them:\n")
		text.WriteString(indented(counted))
	}
	return text.String()
}

func declarationCount(count int, more string) string {
	if count == 1 {
		return "1 " + more + "declaration"
	}
	return fmt.Sprintf("%d %sdeclarations", count, more)
}

func indented(entries []string) string {
	var text strings.Builder
	for _, entry := range entries[:min(len(entries), maxOutlineFiles)] {
		text.WriteString("\t" + entry + "\n")
	}
	if len(entries) > maxOutlineFiles {
		fmt.Fprintf(&text, "\t... and %d more\n", len(entries)-maxOutlineFiles)
	}
	return text.String()
}
