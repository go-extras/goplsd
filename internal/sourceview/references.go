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
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// The limits of the answer are about those of the engine.
const (
	maxUseLines   = 100 // with their text
	maxUseNumbers = 400 // of more lines
	maxUseFiles   = 200 // of still more lines, only with their number
	maxLineLength = 160
	maxSameUses   = 8 // declarations of one name whose uses are listed
)

// use is a name in a file that can mean a symbol.
type use struct {
	at        token.Pos
	qualifier string // the name before the dot, if it is one
	selected  bool   // after a dot
	key       bool   // of a composite literal
}

// using is a file that has the names of a call.
type using struct {
	*sourceFile
	importPath string
	imports    imports
	declared   map[token.Pos]bool // the names in declarations
	uses       map[string][]use   // for the last part of each name
}

// references lists the uses of symbols by their names.
func (v *View) references(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	return v.uses(ctx, arguments, showReferences)
}

// calls lists the functions that use a function, or the lines of the function
// with calls. A path between two functions needs types.
func (v *View) calls(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params callArguments
	if json.Unmarshal(arguments, &params) != nil || params.From != "" || !slices.Contains([]string{"", "callers", "callees"}, params.Direction) {
		return Answer{}, ErrNoAnswer
	}
	if params.Direction == "callees" {
		return v.uses(ctx, arguments, showCallees)
	}
	return v.uses(ctx, arguments, showCallers)
}

// show selects what an answer lists.
type show int

const (
	showReferences show = iota
	showCallers
	showCallees
)

func (v *View) uses(ctx context.Context, arguments json.RawMessage, show show) (Answer, error) {
	var params callArguments
	if json.Unmarshal(arguments, &params) != nil {
		return Answer{}, ErrNoAnswer
	}
	names := plainNames(severalSymbols(params.Symbol))
	if len(names) == 0 {
		return Answer{}, ErrNoAnswer
	}
	if params.File != "" {
		params.File = v.path(params.File)
	}
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	used := tree.imports(ctx, params.File)
	meanings := used.meanings(names)
	files, found, err := v.usesOf(ctx, tree, meanings)
	absent := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return len(found[name]) != 0 })
	var unfound unfound
	if err == nil {
		unfound, err = v.notFound(ctx, tree, absent, params.File, meanings)
	}
	// Without types, only a single close match is worth its uses.
	followed := make(map[string][]string)
	for _, near := range unfound.near {
		if len(near) == 1 && show == showReferences {
			followed[near[0].qualifiedName()] = []string{near[0].importPath + "." + near[0].name}
		}
	}
	var nearFiles []*using
	var nearFound map[string][]place
	if err == nil && len(followed) != 0 {
		nearFiles, nearFound, err = v.usesOf(ctx, tree, followed)
	}
	if err = errors.Join(err, tree.Close()); err != nil {
		return Answer{}, err
	}
	if show == showCallers && !params.IncludeTests {
		files = slices.DeleteFunc(files, func(file *using) bool { return isTest(file.path) })
	}
	var text strings.Builder
	if show != showCallees {
		text.WriteString("Found by name only, so a line can also mean another symbol with the same name. ")
	}
	text.WriteString(v.relativePaths() + "\n")
	for _, name := range names {
		meant, _ := best(found[name], params.File, used.paths)
		switch {
		case len(meant) == 0:
		case len(meant) > 1 && (show != showReferences || len(meant) > maxSameUses):
			fmt.Fprintf(&text, "%s is ambiguous. Qualify it with the package path and the type:\n%s", name, v.placeList(meant, nil))
		case show == showCallees:
			v.writeCallees(&text, name, meant[0])
		default:
			v.writeUses(&text, name, meant, files, show, len(names))
		}
	}
	for _, name := range absent {
		near := unfound.near[name]
		if len(near) == 0 {
			continue
		}
		text.WriteString(insteadOf(name, near))
		if instead := near[0].qualifiedName(); len(near) == 1 && len(nearFound[instead]) != 0 {
			v.writeUses(&text, instead, nearFound[instead], nearFiles, show, len(names))
		} else {
			text.WriteString(v.placeList(near, nil))
		}
	}
	missing := "symbols of dependencies and the standard library"
	if len(absent) == len(names) && len(unfound.near) == 0 {
		if unfound.unclear {
			return Answer{}, ErrNoAnswer
		}
		return Answer{Text: unfound.text(), CanMiss: tree.canMiss(missing)}, nil
	}
	text.WriteString(unfound.text())
	switch {
	case show == showReferences || params.Depth == 1:
	case show == showCallees:
		missing += ", and the calls of the called functions"
	default:
		missing += ", and the callers of the callers"
	}
	return Answer{Text: text.String(), CanMiss: tree.canMiss(missing)}, nil
}

// usesOf returns the files that have the names, tests last, and what the
// names can mean.
func (v *View) usesOf(ctx context.Context, tree *sources, meanings map[string][]string) (files []*using, found map[string][]place, err error) {
	wanted := make(map[string]bool)
	for name := range meanings {
		wanted[lastName(name)] = true
	}
	found = make(map[string][]place)
	var mu sync.Mutex
	err = tree.each(ctx, func(file watch.GoFile, content []byte) {
		mentioned := false
		for name := range wanted {
			mentioned = mentioned || bytes.Contains(content, []byte(name))
		}
		importPath, ok := v.importPath(filepath.Dir(file.Path))
		if !mentioned || !ok || !v.selected(file.Path, content) {
			return
		}
		parsed := parse(file.Path, content)
		if parsed == nil {
			return
		}
		next := &using{sourceFile: parsed, importPath: importPath, imports: importsOf(parsed), declared: make(map[token.Pos]bool), uses: usesIn(parsed.syntax, wanted)}
		for _, s := range symbols(parsed.syntax) {
			next.declared[s.at] = true
		}
		places := parsed.places(importPath, meanings)
		mu.Lock()
		defer mu.Unlock()
		files = append(files, next)
		for name, list := range places {
			found[name] = append(found[name], list...)
		}
	})
	slices.SortFunc(files, func(a, b *using) int {
		return cmp.Or(cmp.Compare(testOrder(a.path), testOrder(b.path)), cmp.Compare(a.path, b.path))
	})
	return files, found, err
}

func usesIn(file *ast.File, wanted map[string]bool) map[string][]use {
	found := make(map[string][]use)
	known := make(map[*ast.Ident]use)
	visit := func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			next := use{selected: true}
			if qualifier, ok := node.X.(*ast.Ident); ok {
				next.qualifier = qualifier.Name
			}
			known[node.Sel] = next
		case *ast.KeyValueExpr:
			if key, ok := node.Key.(*ast.Ident); ok {
				known[key] = use{key: true}
			}
		case *ast.Ident:
			if wanted[node.Name] {
				next := known[node]
				next.at = node.Pos()
				found[node.Name] = append(found[node.Name], next)
			}
		}
		return true
	}
	for _, decl := range file.Decls { // not the name of the package
		ast.Inspect(decl, visit)
	}
	return found
}

// declares reports whether one of the declarations is at a position of the file.
func (f *using) declares(at token.Pos, meant []place) bool {
	return slices.ContainsFunc(meant, func(p place) bool { return f.path == p.path && at == p.at })
}

// means reports whether a use can mean a declaration.
func (f *using) means(u use, p place) bool {
	if f.declared[u.at] {
		return f.path == p.path && u.at == p.at
	}
	imported := ""
	if u.qualifier != "" {
		imported = f.imports.named(u.qualifier, p)
	}
	if strings.Contains(p.name, ".") {
		// A method or a field. The name of a package does not have any.
		return (u.selected || u.key) && imported == ""
	}
	if u.selected {
		return imported == p.importPath
	}
	return filepath.Dir(f.path) == filepath.Dir(p.path) || slices.ContainsFunc(f.syntax.Imports, func(spec *ast.ImportSpec) bool {
		return spec.Name != nil && spec.Name.Name == "." && spec.Path.Value == strconv.Quote(p.importPath)
	})
}

// named returns the import path of the package that a file calls by a name, or
// "". An import without a name shows the one of its package only by its path,
// except for the package of p.
func (i imports) named(name string, p place) string {
	if path := i.names[name]; path != "" {
		return path
	}
	if name == p.syntax.Name.Name && slices.Contains(i.paths, p.importPath) {
		return p.importPath
	}
	if at := slices.IndexFunc(i.paths, func(path string) bool { return path != p.importPath && defaultName(path) == name }); at >= 0 {
		return i.paths[at]
	}
	return ""
}

// writeUses lists each line once, because without types it can mean any of the
// declarations.
func (v *View) writeUses(text *strings.Builder, name string, meant []place, files []*using, show show, names int) {
	type group struct {
		*using
		lines []int
		first map[int]token.Pos // the first use in each line
	}
	var groups []group
	total := 0
	for _, file := range files {
		next := group{using: file, first: make(map[int]token.Pos)}
		for _, u := range file.uses[lastName(name)] {
			declares := file.declares(u.at, meant)
			if !slices.ContainsFunc(meant, func(p place) bool { return file.means(u, p) }) || declares && show == showCallers {
				continue
			}
			line := file.line(u.at)
			if _, known := next.first[line]; !known {
				next.lines = append(next.lines, line)
				next.first[line] = u.at
			}
			if declares {
				next.first[line] = u.at
			}
		}
		if len(next.lines) != 0 {
			slices.Sort(next.lines)
			total += len(next.lines)
			groups = append(groups, next)
		}
	}
	if total == 0 {
		fmt.Fprintf(text, "%s: no uses.\n", name)
		return
	}
	with := ", with the declaration"
	switch {
	case show == showCallers:
		with = ""
	case len(meant) > 1:
		with = fmt.Sprintf(", with %d declarations", len(meant))
	}
	fmt.Fprintf(text, "%s: %s in %s%s.\n", name, countLines(total), countFiles(len(groups)), with)
	left, numbers, summaries := maxUseLines/names, maxUseNumbers/names, maxUseFiles/names
	for i, next := range groups {
		file := v.short(next.path)
		if len(next.lines) <= left {
			left -= len(next.lines)
			text.WriteString(file + "\n")
			lines := bytes.Split(next.content, []byte("\n"))
			for _, line := range next.lines {
				where := next.function(next.first[line])
				if next.declares(next.first[line], meant) {
					where = "declaration"
				}
				if where != "" {
					where = " " + where
				}
				fmt.Fprintf(text, "\t%d%s: %s\n", line, where, sourceLine(lines, line))
			}
			continue
		}
		left = 0
		if len(next.lines) > numbers {
			numbers = 0
			if summaries == 0 {
				fmt.Fprintf(text, "... and %s\n", countFiles(len(groups)-i))
				break
			}
			summaries--
			fmt.Fprintf(text, "%s: %s\n", file, countLines(len(next.lines)))
			continue
		}
		numbers -= len(next.lines)
		list := make([]string, len(next.lines))
		for i, line := range next.lines {
			list[i] = strconv.Itoa(line)
		}
		fmt.Fprintf(text, "%s: %s\n", file, strings.Join(list, ", "))
	}
}

// writeCallees lists the lines of a function with calls or conversions, which
// look the same without types.
func (v *View) writeCallees(text *strings.Builder, name string, p place) {
	var lines []int
	hasBody := false
	for _, decl := range p.syntax.Decls {
		if function, ok := decl.(*ast.FuncDecl); ok && function.Name.Pos() == p.at && function.Body != nil {
			hasBody = true
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if call, ok := node.(*ast.CallExpr); ok {
					lines = append(lines, p.line(call.Lparen))
				}
				return true
			})
		}
	}
	if !hasBody {
		fmt.Fprintf(text, "%s in %s is not a function with a body, so there are no calls to list.\n", name, v.position(p.path, p.line(p.at)))
		return
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	fmt.Fprintf(text, "%s: calls in %s of %s.\n", name, countLines(len(lines)), v.position(p.path, p.line(p.at)))
	source := bytes.Split(p.content, []byte("\n"))
	for i, line := range lines {
		if i == maxUseLines {
			fmt.Fprintf(text, "\t... and %d more\n", len(lines)-i)
			break
		}
		fmt.Fprintf(text, "\t%d: %s\n", line, sourceLine(source, line))
	}
}

func countLines(count int) string {
	if count == 1 {
		return "1 line"
	}
	return strconv.Itoa(count) + " lines"
}

// function names the function around a position, as in "in (*T).Method".
func (f *sourceFile) function(at token.Pos) string {
	for _, decl := range f.syntax.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || at < function.Pos() || at >= function.End() {
			continue
		}
		receiver := receiverName(function)
		if receiver == "" {
			return "in " + function.Name.Name
		}
		if _, pointer := function.Recv.List[0].Type.(*ast.StarExpr); pointer {
			receiver = "(*" + receiver + ")"
		}
		return "in " + receiver + "." + function.Name.Name
	}
	return ""
}

func sourceLine(lines [][]byte, line int) string {
	if line < 1 || line > len(lines) {
		return "" // The file has syntax errors.
	}
	text := []rune(strings.TrimSpace(string(lines[line-1])))
	if len(text) > maxLineLength {
		return string(text[:maxLineLength]) + "..."
	}
	return string(text)
}
