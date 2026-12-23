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

// api leaves out what a file of a package tells only to its own package: the
// imports that no shown declaration uses and unexported fields. The text of a
// file that then shows nothing is empty. A list of declarations stays as it
// is, because it can explain code of the same package.
func api(c code) string {
	if c.list {
		return c.source
	}
	file, source, base := c.file, c.source, c.set.File(c.file.FileStart)
	var edits []edit
	private := make(map[*ast.Field]bool)
	var imports []*ast.GenDecl
	declarations := false
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if ok && general.Tok == token.IMPORT {
			imports = append(imports, general)
			continue
		}
		declarations = true
		if !ok {
			continue
		}
		for _, spec := range general.Specs {
			named, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if structure, ok := named.Type.(*ast.StructType); ok {
				edits = append(edits, privateFields(base, structure, source, private)...)
			}
		}
	}
	if !declarations && file.Doc == nil {
		return ""
	}
	used := qualifiers(file, private)
	var kept []string
	for _, decl := range imports {
		for _, spec := range decl.Specs {
			if spec, ok := spec.(*ast.ImportSpec); ok && needed(spec, used) {
				kept = append(kept, source[base.Offset(spec.Pos()):base.Offset(spec.End())])
			}
		}
	}
	for i, decl := range imports {
		start := decl.Pos()
		if decl.Doc != nil {
			start = decl.Doc.Pos()
		}
		text := ""
		if i == 0 {
			text = importText(kept)
		}
		edits = append(edits, edit{base.Offset(start), nextLine(source, base.Offset(decl.End())), text})
	}
	return apply(source, edits)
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

func thisLine(source string, offset int) int {
	return strings.LastIndexByte(source[:offset], '\n') + 1
}

func nextLine(source string, offset int) int {
	if end := strings.IndexByte(source[offset:], '\n'); end >= 0 {
		return offset + end + 1
	}
	return len(source)
}

func importText(specs []string) string {
	switch len(specs) {
	case 0:
		return ""
	case 1:
		return "import " + specs[0] + "\n"
	}
	return "import (\n\t" + strings.Join(specs, "\n\t") + "\n)\n"
}

// privateFields replaces the unexported fields of a struct with a comment, as
// go doc does. An embedded type stays, because its methods can be exported.
func privateFields(base *token.File, structure *ast.StructType, source string, private map[*ast.Field]bool) []edit {
	var edits []edit
	fields := structure.Fields.List
	before := structure.Fields.Opening
	for i, field := range fields {
		first, after := field.Pos(), structure.Fields.Closing
		if field.Doc != nil {
			first = field.Doc.Pos()
		}
		if i+1 < len(fields) {
			after = fields[i+1].Pos()
		}
		alone := base.Line(before) < base.Line(first) && base.Line(field.End()) < base.Line(after)
		before = field.End()
		if !alone || len(field.Names) == 0 || slices.ContainsFunc(field.Names, (*ast.Ident).IsExported) {
			continue
		}
		private[field] = true
		edits = append(edits, edit{thisLine(source, base.Offset(first)), nextLine(source, base.Offset(field.End())), ""})
	}
	if len(edits) != 0 {
		end := base.Offset(structure.Fields.Closing)
		start := thisLine(source, end)
		edits = append(edits, edit{start, start, source[start:end] + "\t// Has unexported fields.\n"})
	}
	return edits
}

// qualifiers returns the names before a dot in the declarations of a file.
// They include all names of packages.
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
	return used
}

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

// needed reports whether the declarations can refer to an import. The name of
// a package can differ from the end of its path, as in "gopkg.in/yaml.v3" and
// "github.com/mattn/go-sqlite3", so a part of the path is enough.
func needed(spec *ast.ImportSpec, used map[string]bool) bool {
	if spec.Name != nil {
		return spec.Name.Name == "." || used[spec.Name.Name]
	}
	name, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return true
	}
	ends := []string{path.Base(name)}
	if majorVersion.MatchString(ends[0]) {
		ends = append(ends, path.Base(path.Dir(name)))
	}
	for qualifier := range used {
		if slices.ContainsFunc(ends, func(end string) bool { return strings.Contains(end, qualifier) }) {
			return true
		}
	}
	return false
}
