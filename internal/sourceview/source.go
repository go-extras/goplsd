package sourceview

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// The limits of go_symbol_source are those of the engine.
const (
	maxSourceSymbols = 20
	maxSameName      = 3        // declarations of one name with their code
	maxSourceLines   = 400      // of one declaration
	maxGroupLines    = 60       // of constants or variables that stay together
	maxSourceBytes   = 60 << 10 // of an answer
)

// place is a declaration that a name can mean.
type place struct {
	symbol
	*sourceFile
	importPath string
	fit        fit
}

// fit says how a name matches a declaration. A lower one is better.
type fit int

const (
	fitQualified fit = iota // lib.T.Method or example.com/lib.T.Method
	fitExact                // T.Method
	fitMember               // Method
	fitNone
)

var receiverForm = regexp.MustCompile(`\(\*?([\pL\pN_./-]+)\)\.`)

// plainName turns (*T).Method into T.Method.
func plainName(name string) string {
	return receiverForm.ReplaceAllString(strings.TrimSpace(name), "$1.")
}

func fitName(name, pkg, importPath, declared string) fit {
	if qualifier, ok := strings.CutSuffix(name, "."+declared); ok &&
		(qualifier == pkg || qualifier == importPath || strings.HasSuffix(importPath, "/"+qualifier)) {
		return fitQualified
	}
	switch {
	case name == declared:
		return fitExact
	case strings.HasSuffix(declared, "."+name):
		return fitMember
	}
	return fitNone
}

// places returns the declarations in a file that the names can mean.
func (v *View) places(name string, content []byte, names []string) map[string][]place {
	importPath, ok := v.importPath(filepath.Dir(name))
	if !ok || !slices.ContainsFunc(names, func(wanted string) bool {
		return bytes.Contains(content, []byte(wanted[strings.LastIndexByte(wanted, '.')+1:]))
	}) {
		return nil
	}
	file := parse(name, content)
	if file == nil {
		return nil
	}
	found := make(map[string][]place)
	for _, declared := range symbols(file.syntax) {
		for _, wanted := range names {
			if kind := fitName(wanted, file.syntax.Name.Name, importPath, declared.name); kind != fitNone {
				found[wanted] = append(found[wanted], place{declared, file, importPath, kind})
			}
		}
	}
	return found
}

// best returns the places that a name means, and others with the same name.
// Names mean first what they mean in the package of file, if it is not empty.
func best(found []place, file string) (meant, others []place) {
	slices.SortFunc(found, func(a, b place) int {
		return cmp.Or(cmp.Compare(a.fit, b.fit), cmp.Compare(testOrder(a.path), testOrder(b.path)), cmp.Compare(a.path, b.path), cmp.Compare(a.at, b.at))
	})
	if file != "" {
		if own := slices.DeleteFunc(slices.Clone(found), func(p place) bool { return filepath.Dir(p.path) != filepath.Dir(file) }); len(own) != 0 {
			found = own
		}
	}
	count := func(limit fit) int {
		end := slices.IndexFunc(found, func(p place) bool { return p.fit > limit })
		if end < 0 {
			return len(found)
		}
		return end
	}
	if qualified := count(fitQualified); qualified != 0 {
		return found[:qualified], nil
	}
	if count(fitExact) == 1 {
		return found[:1], found[1:]
	}
	return found, nil
}

func testOrder(file string) int {
	if isTest(file) {
		return 1
	}
	return 0
}

// source shows the code of declarations. It needs no types for that.
func (v *View) source(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params callArguments
	if err := json.Unmarshal(arguments, &params); err != nil || len(params.Symbols) == 0 || len(params.Symbols) > maxSourceSymbols {
		return Answer{}, ErrNoAnswer
	}
	if params.File != "" {
		params.File = filepath.Clean(watch.ArgumentPath(v.Root, params.File))
	}
	names := plainNames(params.Symbols)
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	var mu sync.Mutex
	found := make(map[string][]place)
	err = tree.each(ctx, func(file watch.GoFile, content []byte) {
		if places := v.places(file.Path, content, names); len(places) != 0 && v.selected(file.Path, content) {
			mu.Lock()
			for name, list := range places {
				found[name] = append(found[name], list...)
			}
			mu.Unlock()
		}
	})
	if err != nil {
		return Answer{}, errors.Join(err, tree.Close())
	}
	out := sourceText{view: v, shown: make(map[string]bool)}
	out.text.WriteString(v.relativePaths() + "\n\n")
	var missing []string
	for _, name := range names {
		if len(found[name]) == 0 {
			missing = append(missing, name)
			continue
		}
		out.symbol(name, found[name], params.File, func(p place) string { return v.methods(ctx, tree, p) })
	}
	if err := tree.Close(); err != nil {
		return Answer{}, err
	}
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}
	if len(found) == 0 {
		return Answer{}, ErrNoAnswer
	}
	if len(missing) != 0 {
		fmt.Fprintf(&out.text, "Not found in the source files of the workspace: %s.\n", strings.Join(missing, ", "))
	}
	return Answer{Text: out.text.String(), CanMiss: tree.canMiss("declarations in dependencies and the standard library, and methods of embedded types")}, nil
}

func plainNames(symbols []string) (names []string) {
	for _, name := range symbols {
		if name = plainName(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// sourceText is an answer with the code of declarations.
type sourceText struct {
	view  *View
	text  strings.Builder
	shown map[string]bool
}

// symbol writes the declarations that a name means.
func (s *sourceText) symbol(name string, found []place, file string, methods func(place) string) {
	meant, others := best(found, file)
	if len(meant) > maxSameName {
		fmt.Fprintf(&s.text, "%s is ambiguous. Qualify it with the package path and the type:\n%s\n", name, s.view.placeList(meant, nil))
		return
	}
	for _, p := range meant {
		s.code(p, "", methods)
	}
	if len(others) != 0 {
		fmt.Fprintf(&s.text, "Other symbols have the name %s:\n%s\n", name, s.view.placeList(others, nil))
	}
}

// code writes the declaration around a place in whole lines. A note follows
// its position.
func (s *sourceText) code(p place, note string, methods func(place) string) {
	from, to := p.around(p.at)
	first, last := p.line(from), p.line(to)
	position := s.view.position(p.path, first)
	if last > first {
		position += fmt.Sprintf("-%d", last)
	}
	if s.shown[position] {
		return
	}
	s.shown[position] = true
	lines := slices.Collect(bytes.Lines(p.content))
	if first < 1 || first > len(lines) {
		return // The file has syntax errors.
	}
	lines = lines[first-1 : max(first, min(last, len(lines)))]
	cut := ""
	if len(lines) > maxSourceLines {
		cut = fmt.Sprintf("Cut. The rest is in the lines %d-%d of the file.\n", first+maxSourceLines, last)
		lines = lines[:maxSourceLines]
	}
	code := bytes.Join(lines, nil)
	if s.text.Len()+len(code) > maxSourceBytes {
		fmt.Fprintf(&s.text, "%s%s\nLeft out, because the answer is long. Ask for it in another call.\n\n", position, note)
		return
	}
	if !bytes.HasSuffix(code, []byte("\n")) {
		code = append(code, '\n')
	}
	fmt.Fprintf(&s.text, "%s%s\n```go\n%s```\n%s", position, note, code, cut)
	if !strings.Contains(p.name, ".") && methods != nil {
		s.text.WriteString(methods(p))
	}
	s.text.WriteString("\n")
}

func (f *sourceFile) line(at token.Pos) int { return f.set.PositionFor(at, false).Line }

// around returns the package-level declaration at a position, with its
// comment. In a group of types it is only the type. The constants of a small
// group stay together, because the value of one can come from another.
func (f *sourceFile) around(at token.Pos) (from, to token.Pos) {
	for _, decl := range f.syntax.Decls {
		if at < decl.Pos() || decl.End() < at {
			continue
		}
		group, ok := decl.(*ast.GenDecl)
		if !ok || !group.Lparen.IsValid() || group.Tok != token.TYPE && f.line(group.End())-f.line(group.Pos()) < maxGroupLines {
			return declarationStart(decl), decl.End()
		}
		for _, spec := range group.Specs {
			if at < spec.Pos() || spec.End() < at {
				continue
			}
			var doc *ast.CommentGroup
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				doc = spec.Doc
			case *ast.ValueSpec:
				doc = spec.Doc
			}
			if doc != nil {
				return doc.Pos(), spec.End()
			}
			return spec.Pos(), spec.End()
		}
	}
	return at, at
}

// methods lists the methods of a type with their lines, by file.
func (v *View) methods(ctx context.Context, tree *sources, p place) string {
	var text strings.Builder
	for _, file := range v.directory(ctx, tree, filepath.Dir(p.path), isTest(p.path)) {
		if file.syntax.Name.Name != p.syntax.Name.Name {
			continue
		}
		var methods []string
		for _, decl := range file.syntax.Decls {
			if method, ok := decl.(*ast.FuncDecl); ok && receiverName(method) == p.name {
				methods = append(methods, fmt.Sprintf("%s:%d", method.Name.Name, file.line(method.Name.Pos())))
			}
		}
		if len(methods) != 0 {
			fmt.Fprintf(&text, "Methods in %s: %s\n", filepath.Base(file.path), strings.Join(methods, ", "))
		}
	}
	return text.String()
}

// placeList lists places with a note for each file.
func (v *View) placeList(places []place, note func(file string) string) string {
	var text strings.Builder
	for _, p := range places[:min(len(places), maxMatches)] {
		fmt.Fprintf(&text, "\t%s.%s (%s) %s", p.syntax.Name.Name, p.name, p.kind, v.position(p.path, p.line(p.at)))
		if note != nil {
			text.WriteString(", " + note(p.path))
		}
		text.WriteString("\n")
	}
	if len(places) > maxMatches {
		fmt.Fprintf(&text, "\t... and %d more\n", len(places)-maxMatches)
	}
	return text.String()
}

// source shows the declarations that only other builds have. For a name that
// the engine did find, it lists the variants in other builds.
func (l *LeftOut) source(ctx context.Context, read Read, paths []string, params callArguments, outcome Outcome) (Supplement, error) {
	names := plainNames(params.Symbols)
	if len(names) > maxSourceSymbols {
		return Supplement{}, nil
	}
	var mu sync.Mutex
	found := make(map[string][]place)
	if err := read(ctx, paths, func(file string, content []byte) {
		for name, list := range l.view.places(file, content, names) {
			mu.Lock()
			found[name] = append(found[name], list...)
			mu.Unlock()
		}
	}); err != nil {
		return Supplement{}, err
	}
	out := sourceText{view: l.view, shown: make(map[string]bool)}
	var variants strings.Builder
	for _, name := range names {
		if len(found[name]) == 0 {
			continue
		}
		meant, _ := best(found[name], params.File)
		if outcome.Failed || outcome.missing(name) {
			for _, p := range meant[:min(len(meant), maxSameName)] {
				out.code(p, ", "+l.selection(p.path), nil)
			}
			meant = meant[min(len(meant), maxSameName):]
		}
		variants.WriteString(l.view.placeList(meant, l.selection))
	}
	text := ""
	if out.text.Len() != 0 {
		text = fmt.Sprintf("The build for %s leaves out the files with these declarations. %s\n\n", l.platform(), l.view.relativePaths()) + out.text.String()
	}
	if variants.Len() != 0 {
		text += fmt.Sprintf("Files that the build for %s leaves out also declare these names. %s\n", l.platform(), l.view.relativePaths()) + variants.String()
	}
	if outcome.Failed && out.text.Len() != 0 {
		return Supplement{Partial: &Answer{Text: text, CanMiss: "the other symbols of the call"}}, nil
	}
	return Supplement{Text: text}, nil
}
