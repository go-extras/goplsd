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
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// The limits of go_symbol_source are those of the engine.
const (
	maxSourceSymbols = 20
	maxSameName      = 3        // declarations of one name with their code
	maxSmallSame     = 10       // of them, if they are small
	maxSmallBytes    = 8 << 10  // of small declarations together
	maxSourceLines   = 400      // of one declaration
	maxGroupLines    = 60       // of constants or variables that stay together
	maxSourceBytes   = 60 << 10 // of all code and lists in an answer. Notes come on top.
	maxSourceMethods = 100      // of one type, with their lines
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
		(qualifier == pkg || qualifier == importPath || strings.HasSuffix(importPath, "/"+qualifier) ||
			strings.HasSuffix(pkg, "_test") && qualifier == importPath+"_test") {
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

// imports are those of a file.
type imports struct {
	paths   []string          // of packages with the name that they declare
	names   map[string]string // the import path for each name that the file gives a package
	unknown bool              // The file could not be read.
}

func importsOf(file *sourceFile) imports {
	found := imports{names: make(map[string]string)}
	if file == nil {
		return found
	}
	for _, spec := range file.syntax.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		switch {
		case err != nil:
		case spec.Name == nil:
			found.paths = append(found.paths, path)
		case spec.Name.Name != "_" && spec.Name.Name != ".":
			found.names[spec.Name.Name] = path
		}
	}
	return found
}

// expand puts the import path in place of a name that the file gives.
func (i imports) expand(symbol string) string {
	qualifier, declared, ok := strings.Cut(symbol, ".")
	if path := i.names[qualifier]; ok && path != "" && !strings.Contains(declared, "/") {
		return path + "." + declared
	}
	return symbol
}

// meanings returns what each name means in a file with these imports.
func (i imports) meanings(names []string) map[string][]string {
	meanings := make(map[string][]string)
	for _, name := range names {
		meanings[name] = []string{i.expand(name)}
	}
	return meanings
}

// mean reports whether a name in file can mean a place. The name of a package
// alone says little: file has to be in the package or to import it.
func (i imports) mean(name, file string, p place) bool {
	return file == "" || p.fit != fitQualified || strings.HasPrefix(i.expand(name), p.importPath+".") ||
		filepath.Dir(p.path) == filepath.Dir(file) || slices.Contains(i.paths, p.importPath)
}

// places returns the declarations in a file that the names can mean. A name
// can have several meanings.
func (v *View) places(name string, content []byte, names map[string][]string) map[string][]place {
	importPath, ok := v.importPath(filepath.Dir(name))
	if !ok || !slices.ContainsFunc(slices.Collect(maps.Keys(names)), func(wanted string) bool { return bytes.Contains(content, []byte(lastName(wanted))) }) {
		return nil
	}
	file := parse(name, content)
	if file == nil {
		return nil
	}
	return file.places(importPath, names)
}

// lastName returns Method for lib.T.Method.
func lastName(name string) string { return name[strings.LastIndexByte(name, '.')+1:] }

func (f *sourceFile) places(importPath string, names map[string][]string) map[string][]place {
	found := make(map[string][]place)
	for _, declared := range symbols(f.syntax) {
		for wanted := range names {
			kind := fitNone
			for _, meaning := range names[wanted] {
				kind = min(kind, fitName(meaning, f.syntax.Name.Name, importPath, declared.name))
			}
			if kind != fitNone {
				found[wanted] = append(found[wanted], place{declared, f, importPath, kind})
			}
		}
	}
	return found
}

// best returns the places that a name means, and others with the same name.
// Names mean first what they mean in file, if it is not empty, and then what
// they mean in the imported packages.
func best(found []place, file string, imported []string) (meant, others []place) {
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
		found = found[:qualified]
		if used := slices.DeleteFunc(slices.Clone(found), func(p place) bool { return !slices.Contains(imported, p.importPath) }); len(used) != 0 {
			found = used
		}
		return found, nil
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
	if err := json.Unmarshal(arguments, &params); err != nil || len(params.Symbols) > maxSourceSymbols {
		return Answer{}, ErrNoAnswer
	}
	if len(params.Symbols) == 0 {
		if params.File == "" {
			return Answer{}, ErrNoAnswer
		}
		path, problem, err := v.named(ctx, params.File)
		if problem != "" || err != nil {
			return Answer{Text: problem, Failed: true}, err
		}
		answer, err := v.outline(ctx, path)
		answer.File = path
		return answer, err
	}
	if positions := Positions(params.Symbols); positions != nil {
		return v.at(ctx, positions)
	}
	if params.File != "" {
		params.File = v.path(params.File)
	}
	names := plainNames(params.Symbols)
	if len(names) == 0 {
		return Answer{}, ErrNoAnswer
	}
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	used := tree.imports(ctx, params.File)
	meanings := used.meanings(names)
	var mu sync.Mutex
	found := make(map[string][]place)
	err = tree.each(ctx, func(file watch.GoFile, content []byte) {
		if places := v.places(file.Path, content, meanings); len(places) != 0 && v.selected(file.Path, content) {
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
	out := newSourceText(v)
	out.text.WriteString(v.relativePaths() + "\n\n")
	var absent []string
	for _, name := range names {
		if len(found[name]) == 0 {
			absent = append(absent, name)
			continue
		}
		meant, others := best(found[name], params.File, used.paths)
		out.symbol(name, meant, others, func(p place) string { return v.methods(ctx, tree, p) })
	}
	unfound, err := v.notFound(ctx, tree, absent, params.File, meanings)
	for _, name := range absent {
		if found := unfound.near[name]; len(found) != 0 {
			out.text.WriteString(insteadOf(name, found) + "\n")
			for _, p := range found {
				out.code(p, "", func(p place) string { return v.methods(ctx, tree, p) })
			}
		}
	}
	if err = errors.Join(err, tree.Close()); err != nil {
		return Answer{}, err
	}
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}
	missing := tree.canMiss("declarations in dependencies and the standard library, and methods of embedded types")
	if len(found) == 0 && len(unfound.near) == 0 {
		if unfound.unclear {
			return Answer{}, ErrNoAnswer
		}
		return Answer{Text: unfound.text(), CanMiss: missing}, nil
	}
	return Answer{Text: out.text.String() + unfound.text(), CanMiss: missing}, nil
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
	view    *View
	text    strings.Builder
	shown   map[string]bool // the positions of declarations
	methods map[string]bool // those of types whose methods are listed, too
	size    int             // of the code and the lists so far
	full    bool            // A list was left out.
	omitted bool            // The code of a declaration was left out.
}

func newSourceText(view *View) sourceText {
	return sourceText{view: view, shown: make(map[string]bool), methods: make(map[string]bool)}
}

// fits reports whether the answer has room for code or a list, and takes it.
func (s *sourceText) fits(part string) bool {
	if s.size+len(part) > maxSourceBytes {
		return false
	}
	s.size += len(part)
	return true
}

// list returns a list if the answer has room for it. It returns a note instead
// of the first one that is left out.
func (s *sourceText) list(list string) string {
	if s.fits(list) {
		return list
	}
	if s.full {
		return ""
	}
	s.full = true
	return "Some lists are left out, because the answer is long. Ask for fewer names in one call.\n\n"
}

// symbol writes the declarations that a name means.
func (s *sourceText) symbol(name string, meant, others []place, methods func(place) string) {
	if len(meant) > maxSameName && !s.small(meant) {
		s.text.WriteString(s.list(fmt.Sprintf("%s is ambiguous. Qualify it with the package path and the type:\n%s\n", name, s.view.placeList(meant, nil))))
		return
	}
	for _, p := range meant {
		s.code(p, "", methods)
	}
	if len(others) != 0 {
		s.text.WriteString(s.list(fmt.Sprintf("Other symbols have the name %s:\n%s\n", name, s.view.placeList(others, nil))))
	}
}

// small reports whether declarations with the same name fit into a short part
// of an answer.
func (s *sourceText) small(places []place) bool {
	if len(places) > maxSmallSame {
		return false
	}
	together := newSourceText(s.view)
	for _, p := range places {
		together.code(p, "", func(place) string { return "" })
	}
	return !together.omitted && together.text.Len() <= maxSmallBytes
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
	list := ""
	if !strings.Contains(p.name, ".") && !s.methods[position] {
		s.methods[position] = true
		list = methods(p)
	}
	if s.shown[position] {
		// The code was an answer about a field of the type.
		if list != "" {
			s.text.WriteString(s.list(position + note + "\n" + list + "\n"))
		}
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
	if !bytes.HasSuffix(code, []byte("\n")) {
		code = append(code, '\n')
	}
	block := fmt.Sprintf("%s%s\n```go\n%s```\n%s", position, note, code, cut)
	if !s.fits(block) {
		s.omitted = true
		fmt.Fprintf(&s.text, "%s%s\nLeft out, because the answer is long. Ask for it in another call.\n\n", position, note)
		return
	}
	s.text.WriteString(block + s.list(list) + "\n")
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
			return specStart(spec), spec.End()
		}
	}
	return at, at
}

// specStart returns the start of a member of a group, with its comment.
func specStart(spec ast.Spec) token.Pos {
	var doc *ast.CommentGroup
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		doc = spec.Doc
	case *ast.ValueSpec:
		doc = spec.Doc
	}
	if doc != nil {
		return doc.Pos()
	}
	return spec.Pos()
}

// methods lists the methods of a type with their lines, by file.
func (v *View) methods(ctx context.Context, tree *sources, p place) string {
	var text strings.Builder
	left := maxSourceMethods
	for _, file := range v.directory(ctx, tree, filepath.Dir(p.path), isTest(p.path)) {
		text.WriteString(file.methods(p, "", &left))
	}
	return text.String()
}

// methods lists the methods of a type in one file, or only counts them if there
// are more than left.
func (f *sourceFile) methods(p place, note string, left *int) string {
	if f.syntax.Name.Name != p.syntax.Name.Name {
		return ""
	}
	var methods []string
	for _, decl := range f.syntax.Decls {
		if method, ok := decl.(*ast.FuncDecl); ok && receiverName(method) == p.name {
			methods = append(methods, fmt.Sprintf("%s:%d", method.Name.Name, f.line(method.Name.Pos())))
		}
	}
	if len(methods) == 0 {
		return ""
	}
	list := strings.Join(methods, ", ")
	if len(methods) > *left {
		list = strconv.Itoa(len(methods))
	} else {
		*left -= len(methods)
	}
	return fmt.Sprintf("Methods in %s%s: %s\n", filepath.Base(f.path), note, list)
}

// methods also lists those in files that the build leaves out.
func (l *LeftOut) methods(ctx context.Context, read Read, p place) string {
	var files []string
	for file := range l.files {
		if filepath.Dir(file) == filepath.Dir(p.path) && (!isTest(file) || isTest(p.path)) {
			files = append(files, file)
		}
	}
	var mu sync.Mutex
	parsed := make(map[string]*sourceFile)
	if err := read(ctx, files, func(name string, content []byte) {
		if file := parse(name, content); file != nil {
			mu.Lock()
			parsed[name] = file
			mu.Unlock()
		}
	}); err != nil {
		return ""
	}
	var text strings.Builder
	left := maxSourceMethods
	for _, name := range slices.Sorted(maps.Keys(parsed)) {
		note := ""
		if l.files[name].out != nil {
			note = ", " + l.selection(name)
		}
		text.WriteString(parsed[name].methods(p, note, &left))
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
	var used imports
	if _, ok := l.files[params.File]; ok {
		if err := read(ctx, []string{params.File}, func(file string, content []byte) {
			used = importsOf(parse(file, content))
		}); err != nil {
			return Supplement{}, err
		}
	}
	meanings := used.meanings(names)
	var mu sync.Mutex
	found := make(map[string][]place)
	if err := read(ctx, paths, func(file string, content []byte) {
		for name, list := range l.view.places(file, content, meanings) {
			mu.Lock()
			found[name] = append(found[name], list...)
			mu.Unlock()
		}
	}); err != nil {
		return Supplement{}, err
	}
	out := newSourceText(l.view)
	var variants strings.Builder
	var absent, unrelated, answered []string
	for _, name := range names {
		switch {
		case slices.ContainsFunc(found[name], func(p place) bool { return used.mean(name, params.File, p) }):
			answered = append(answered, name)
		case !outcome.missing(name):
		case len(found[name]) == 0:
			absent = append(absent, name)
		default:
			unrelated = append(unrelated, name)
		}
		if len(found[name]) == 0 {
			continue
		}
		meant, _ := best(found[name], params.File, used.paths)
		if outcome.Failed || outcome.missing(name) {
			for _, p := range meant[:min(len(meant), maxSameName)] {
				out.code(p, ", "+l.selection(p.path), func(p place) string { return l.methods(ctx, read, p) })
			}
			meant = meant[min(len(meant), maxSameName):]
		}
		variants.WriteString(out.list(l.view.placeList(meant, l.selection)))
	}
	text := ""
	if out.text.Len() != 0 {
		text = fmt.Sprintf("The build for %s leaves out the files with these declarations. %s\n\n", l.platform(), l.view.relativePaths()) + out.text.String()
	}
	if variants.Len() != 0 {
		text += fmt.Sprintf("Files that the build for %s leaves out also declare these names. %s\n", l.platform(), l.view.relativePaths()) + variants.String()
	}
	if outcome.Failed && out.text.Len() != 0 {
		if len(absent) != 0 {
			text += fmt.Sprintf("Not found in this module: %s.\n", strings.Join(absent, ", "))
		}
		if wanted := (missing{names: slices.Concat(absent, unrelated), similar: len(absent) == 0}); len(wanted.names) != 0 {
			text += l.view.otherModules(ctx, l.view.withImports(ctx, wanted, params))
		}
		return Supplement{Partial: &Answer{Text: text, CanMiss: "the other symbols of the call"}}, nil
	}
	return Supplement{Text: text, found: answered}, nil
}
