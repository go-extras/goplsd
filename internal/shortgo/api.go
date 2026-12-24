package shortgo

import (
	"go/ast"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// heading is the first line about a package in an answer.
var heading = regexp.MustCompile(`(?m)^"[^"\n]+" \(package [^()\n]+\)\n`)

// exported applies api to the files in a text. The text can describe several
// packages, and it says which of them export nothing.
func exported(part string) string {
	var text, section strings.Builder
	files, names := false, false // in this section
	finish := func() {
		content := section.String()
		if files && !names {
			below := len(content)
			if first := heading.FindStringIndex(content); first != nil && first[0] == 0 {
				below = first[1]
			}
			content = content[:below] + "It exports no names.\n" + content[below:]
		}
		text.WriteString(content)
		section.Reset()
		files, names = false, false
	}
	dropped := false
	for _, p := range pieces(part) {
		before := p.before
		if dropped {
			before = strings.TrimPrefix(before, "\n")
		}
		for {
			next := heading.FindStringIndex(before)
			if next == nil {
				break
			}
			section.WriteString(before[:next[0]])
			finish()
			section.WriteString(before[next[0]:next[1]])
			before = before[next[1]:]
		}
		if p.block == "" {
			section.WriteString(before + p.raw)
			continue
		}
		files = true
		short, ok := parsed(p.block, func(c code) string {
			shown, declares := api(c)
			names = names || declares
			return shown
		})
		if !ok {
			names = true // unknown
		}
		if dropped = ok && short == ""; dropped {
			// The line that introduces the file disappears, too.
			section.WriteString(before[:strings.LastIndexByte(strings.TrimSuffix(before, "\n"), '\n')+1])
			continue
		}
		section.WriteString(before + p.with(short))
	}
	finish()
	return text.String()
}

// api leaves out what a file of a package tells only to its own package: the
// imports that no shown declaration uses and unexported fields. The text of a
// file that then shows nothing is empty. A list of declarations stays as it
// is, because it can explain code of the same package.
func api(c code) (text string, declares bool) {
	if c.list {
		return c.source, true
	}
	file, source, base := c.file, c.source, c.set.File(c.file.FileStart)
	var edits []edit
	private := make(map[*ast.Field]bool)
	var imports []*ast.GenDecl
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if ok && general.Tok == token.IMPORT {
			imports = append(imports, general)
			continue
		}
		declares = true
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			if named, ok := spec.(*ast.TypeSpec); ok {
				if structure, ok := named.Type.(*ast.StructType); ok {
					edits = append(edits, privateFields(base, structure, source, private)...)
				}
			}
		}
	}
	if !declares && file.Doc == nil {
		return "", false
	}
	edits = append(edits, usedImports(base, imports, source, qualifiers(file, private))...)
	return apply(source, edits), declares
}

// usedImports replaces all imports with those that the declarations can use.
func usedImports(base *token.File, imports []*ast.GenDecl, source string, used map[string]bool) []edit {
	var specs []*ast.ImportSpec
	for _, decl := range imports {
		for _, spec := range decl.Specs {
			if spec, ok := spec.(*ast.ImportSpec); ok {
				specs = append(specs, spec)
			}
		}
	}
	var kept []string
	for _, spec := range needed(specs, used) {
		kept = append(kept, source[base.Offset(spec.Pos()):base.Offset(spec.End())])
	}
	var edits []edit
	for i, decl := range imports {
		start := decl.Pos()
		if decl.Doc != nil {
			start = decl.Doc.Pos()
		}
		from, to, alone := wholeLines(source, base.Offset(start), base.Offset(decl.End()))
		if !alone {
			return nil // The file is not formatted. It keeps its imports.
		}
		text := ""
		if i == 0 {
			text = importText(kept)
		}
		edits = append(edits, edit{from, to, text})
	}
	return edits
}

// An edit replaces a part of a text.
type edit struct {
	from, to int
	text     string
}

func apply(source string, edits []edit) string {
	if len(edits) == 0 {
		return source
	}
	slices.SortFunc(edits, func(a, b edit) int { return a.from - b.from })
	var text strings.Builder
	last := 0
	for _, e := range edits {
		text.WriteString(source[last:e.from])
		text.WriteString(e.text)
		last = e.to
	}
	text.WriteString(source[last:])
	return withoutBlankRuns(text.String())
}

// wholeLines extends a range to whole lines, with a comment behind it. It
// reports whether these lines have no other code.
func wholeLines(source string, start, end int) (from, to int, alone bool) {
	from = lineStart(source, start)
	to = len(source)
	if length := strings.IndexByte(source[end:], '\n'); length >= 0 {
		to = end + length + 1
	}
	rest := strings.TrimSpace(source[end:to])
	return from, to, blank(source[from:start]) && (rest == "" || strings.HasPrefix(rest, "//"))
}

func lineStart(source string, offset int) int {
	return strings.LastIndexByte(source[:offset], '\n') + 1
}

func blank(text string) bool { return strings.TrimSpace(text) == "" }

func importText(specs []string) string {
	switch len(specs) {
	case 0:
		return ""
	case 1:
		return "import " + specs[0] + "\n"
	}
	return "import (\n\t" + strings.Join(specs, "\n\t") + "\n)\n"
}

const hasPrivate = "// Has unexported fields.\n"

// privateFields replaces the unexported fields of a struct with a comment, as
// go doc does. An embedded type stays, because its methods can be exported. A
// field that shares a line with other code stays, too.
func privateFields(base *token.File, structure *ast.StructType, source string, private map[*ast.Field]bool) []edit {
	var nested, removed []edit
	for _, field := range structure.Fields.List {
		first, last := field.Pos(), field.End()
		if field.Doc != nil {
			first = field.Doc.Pos()
		}
		if field.Comment != nil {
			last = field.Comment.End() // It can have several lines.
		}
		from, to, alone := wholeLines(source, base.Offset(first), base.Offset(last))
		if alone && len(field.Names) != 0 && !slices.ContainsFunc(field.Names, (*ast.Ident).IsExported) {
			private[field] = true
			removed = append(removed, edit{from, to, ""})
			continue
		}
		ast.Inspect(field.Type, func(node ast.Node) bool {
			inner, ok := node.(*ast.StructType)
			if ok {
				nested = append(nested, privateFields(base, inner, source, private)...)
			}
			return !ok
		})
	}
	if len(removed) != 0 {
		closing := base.Offset(structure.Fields.Closing)
		start := lineStart(source, closing)
		if indent := source[start:closing]; blank(indent) {
			removed = append(removed, edit{start, start, indent + "\t" + hasPrivate})
		} else {
			// Other code stands before the brace.
			at := &removed[len(removed)-1]
			line := source[at.from:at.to]
			at.text = line[:len(line)-len(strings.TrimLeft(line, " \t"))] + hasPrivate
		}
	}
	return append(nested, removed...)
}

// qualifiers returns the names before a dot in the declarations of a file,
// except those that the file itself declares. They include all names of
// packages.
func qualifiers(file *ast.File, skipped map[*ast.Field]bool) map[string]bool {
	used := make(map[string]bool)
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.Field:
			return !skipped[node]
		case *ast.SelectorExpr:
			if name, ok := node.X.(*ast.Ident); ok {
				used[name.Name] = true
			}
		}
		return true
	})
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				delete(used, spec.Name.Name)
			case *ast.ValueSpec:
				for _, name := range spec.Names {
					delete(used, name.Name)
				}
			}
		}
	}
	return used
}

// needed returns the imports that the declarations can refer to. The name of a
// package is not always the end of its path. If a name fits no import, all
// imports that could have it stay. An import too many does no harm.
func needed(specs []*ast.ImportSpec, used map[string]bool) []*ast.ImportSpec {
	needs := make(map[*ast.ImportSpec]bool)
	unsure := make(map[*ast.ImportSpec]bool)
	found := make(map[string]bool)
	for _, spec := range specs {
		names := []string{""}
		if spec.Name != nil {
			names[0] = spec.Name.Name
			needs[spec] = names[0] == "."
		} else {
			names = usualNames(spec.Path.Value)
			unsure[spec] = true
		}
		for _, name := range names {
			if used[name] {
				needs[spec], found[name] = true, true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(specs), func(spec *ast.ImportSpec) bool {
		return !needs[spec] && (!unsure[spec] || len(found) == len(used))
	})
}

var (
	majorVersion  = regexp.MustCompile(`^v[0-9]+$`)
	versionSuffix = regexp.MustCompile(`\.v[0-9]+$`)
)

// usualNames returns the names that a package with a quoted path mostly has:
// yaml for "gopkg.in/yaml.v3", sqlite3 for "github.com/mattn/go-sqlite3" and
// rand for "math/rand/v2".
func usualNames(quoted string) []string {
	name, err := strconv.Unquote(quoted)
	if err != nil {
		return nil
	}
	last := path.Base(name)
	names := []string{last}
	if majorVersion.MatchString(last) {
		last = path.Base(path.Dir(name))
	}
	last = versionSuffix.ReplaceAllString(last, "")
	return append(names, last, strings.TrimPrefix(last, "go-"), strings.TrimSuffix(last, "-go"), strings.TrimSuffix(last, ".go"))
}
