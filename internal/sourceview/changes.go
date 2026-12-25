package sourceview

import (
	"bytes"
	"cmp"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"slices"
	"strings"
)

// FileVersion is a Go file in one version of a project.
type FileVersion struct {
	Path    string // with slashes, relative to the same directory for all files
	Content []byte
}

// ChangeKind says how a declaration differs between two versions.
type ChangeKind int

// These are the ways in which a declaration can differ.
const (
	Added ChangeKind = iota
	Changed
	Commented // Only its comments or the spaces are different.
	Removed
)

// Change is a declaration that is different in two versions of a package. The
// file and the lines of a removed one are those in the old version.
type Change struct {
	Kind        ChangeKind
	File        string
	First, Last int
	Names       []string    // as in T.Method, and several for "var a, b int"
	Token       token.Token // FUNC, TYPE, CONST or VAR
	Head        string      // the signature or the first part of a type, in one line
	Before      string      // the head in the old version, if it is different
	Source      string
}

// PackageChange has the changes in one package.
type PackageChange struct {
	Directory string
	Name      string
	Changes   []Change
	Rest      []string // files that differ without a change of a declaration
	Broken    []string // files with syntax errors, so that declarations can be missing
}

// Compare returns the declarations that are different in two versions of the
// files that differ. The place in a package has no meaning for Go, so a
// declaration that is now in another file of its package has not changed.
func Compare(before, after []FileVersion) []PackageChange {
	type packageKey struct{ directory, name string }
	type versions struct{ old, new []declared }
	packages := make(map[packageKey]*versions)
	broken := make(map[packageKey][]string)
	files := make(map[packageKey][]string) // of the new version
	add := func(version FileVersion, list func(*versions) *[]declared) (packageKey, bool) {
		file, incomplete := parseVersion(version)
		if file == nil {
			return packageKey{path.Dir(version.Path), ""}, true
		}
		key := packageKey{path.Dir(version.Path), file.syntax.Name.Name}
		if packages[key] == nil {
			packages[key] = new(versions)
		}
		all := list(packages[key])
		*all = append(*all, file.declared()...)
		return key, incomplete
	}
	for _, version := range before {
		add(version, func(v *versions) *[]declared { return &v.old })
	}
	for _, version := range after {
		key, incomplete := add(version, func(v *versions) *[]declared { return &v.new })
		files[key] = append(files[key], version.Path)
		if incomplete {
			broken[key] = append(broken[key], version.Path)
		}
	}
	var changes []PackageChange
	for key, both := range packages {
		changes = append(changes, PackageChange{Directory: key.directory, Name: key.name, Changes: differences(both.old, both.new)})
	}
	for key := range broken {
		if packages[key] == nil {
			changes = append(changes, PackageChange{Directory: key.directory, Name: key.name})
		}
	}
	for i := range changes {
		change := &changes[i]
		key := packageKey{change.Directory, change.Name}
		change.Broken = broken[key]
		for _, file := range files[key] {
			named := func(c Change) bool { return c.Kind != Removed && c.File == file }
			if !slices.ContainsFunc(change.Changes, named) && !slices.Contains(change.Broken, file) {
				change.Rest = append(change.Rest, file)
			}
		}
		slices.Sort(change.Rest)
		slices.Sort(change.Broken)
	}
	slices.SortFunc(changes, func(a, b PackageChange) int {
		return cmp.Or(cmp.Compare(a.Directory, b.Directory), cmp.Compare(a.Name, b.Name))
	})
	return slices.DeleteFunc(changes, func(c PackageChange) bool { return len(c.Changes)+len(c.Rest)+len(c.Broken) == 0 })
}

// declared is a declaration of one version.
type declared struct {
	Change
	key     string // the names, for the comparison
	content string // with comments
	code    string // without comments and spaces
	head    string // the code of it in full
}

// parseVersion returns nil for a file without a package clause.
func parseVersion(version FileVersion) (file *sourceFile, incomplete bool) {
	// A checkout on Windows can have other line ends than the repository.
	content := bytes.ReplaceAll(version.Content, []byte("\r\n"), []byte("\n"))
	set := token.NewFileSet()
	syntax, err := parser.ParseFile(set, version.Path, content, parser.ParseComments|parser.SkipObjectResolution)
	if syntax == nil || syntax.Name == nil || syntax.Name.Name == "" {
		return nil, true
	}
	return &sourceFile{path: version.Path, content: content, set: set, syntax: syntax}, err != nil
}

// declared returns all functions, types, and specifications of constants and
// variables of a file. Those without a name are left out.
func (f *sourceFile) declared() []declared {
	var all []declared
	add := func(from, to, head, headEnd token.Pos, kind token.Token, comments [2]*ast.CommentGroup, names ...string) {
		keyword := ""
		if kind != token.FUNC {
			keyword = kind.String() + " "
		}
		if names = slices.DeleteFunc(names, func(name string) bool { return name == "_" }); len(names) == 0 {
			return
		}
		text, directives := commentsOf(comments[:]...)
		all = append(all, declared{
			File: f.path, First: f.line(from), Last: f.line(to), Names: names, Token: kind,
			Head: keyword + f.oneLine(head, headEnd), Source: f.lines(from, to),
			key: strings.Join(names, " "), content: text + keyword + f.text(head, to), code: directives + keyword + codeOf(f.text(head, to)), head: keyword + codeOf(f.text(head, headEnd)),
		})
	}
	for _, decl := range f.syntax.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			end := decl.End()
			if decl.Body != nil {
				end = decl.Body.Lbrace
			}
			name := decl.Name.Name
			if receiver := receiverName(decl); receiver != "" {
				name = receiver + "." + name
			}
			add(declarationStart(decl), decl.End(), decl.Pos(), end, token.FUNC, [2]*ast.CommentGroup{decl.Doc}, name)
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				from, end, doc := specStart(spec), spec.End(), decl.Doc
				if !decl.Lparen.IsValid() {
					from, end = declarationStart(decl), decl.End()
				}
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if decl.Lparen.IsValid() {
						doc = spec.Doc
					}
					add(from, end, spec.Pos(), typeHead(spec), decl.Tok, [2]*ast.CommentGroup{doc, spec.Comment}, spec.Name.Name)
				case *ast.ValueSpec:
					if decl.Lparen.IsValid() {
						doc = spec.Doc
					}
					names := make([]string, len(spec.Names))
					for i, name := range spec.Names {
						names[i] = name.Name
					}
					add(from, end, spec.Pos(), spec.End(), decl.Tok, [2]*ast.CommentGroup{doc, spec.Comment}, names...)
				}
			}
		}
	}
	return all
}

// commentsOf returns the comments, and those of them that change the code, such
// as //go:embed.
func commentsOf(groups ...*ast.CommentGroup) (text, directives string) {
	var all, some strings.Builder
	for _, group := range groups {
		if group == nil {
			continue
		}
		for _, comment := range group.List {
			all.WriteString(comment.Text + "\n")
			if strings.HasPrefix(comment.Text, "//go:") || strings.HasPrefix(comment.Text, "//export ") {
				some.WriteString(comment.Text + "\n")
			}
		}
	}
	return all.String(), some.String()
}

// lines returns the whole lines around a part of the file.
func (f *sourceFile) lines(from, to token.Pos) string {
	file := f.set.File(f.syntax.FileStart)
	start, end := file.Offset(from), file.Offset(to)
	if start > end || end > len(f.content) {
		return ""
	}
	start = bytes.LastIndexByte(f.content[:start], '\n') + 1
	if rest := bytes.IndexByte(f.content[end:], '\n'); rest >= 0 {
		end += rest
	} else {
		end = len(f.content)
	}
	return string(f.content[start:end])
}

// codeOf returns the tokens of a part of a file, without comments and what
// gofmt adds or removes when it changes the lines.
func codeOf(source string) string {
	set := token.NewFileSet()
	var tokens scanner.Scanner
	tokens.Init(set.AddFile("", set.Base(), len(source)), []byte(source), nil, 0)
	var code strings.Builder
	for separator := ""; ; {
		_, kind, literal := tokens.Scan()
		switch kind {
		case token.EOF:
			return code.String()
		case token.SEMICOLON, token.COMMA: // A line end is a semicolon, too.
			separator = kind.String() + " "
			continue
		case token.RPAREN, token.RBRACK, token.RBRACE:
		default:
			code.WriteString(separator)
		}
		separator = ""
		code.WriteString(cmp.Or(literal, kind.String()) + " ")
	}
}

// differences compares the declarations of a package. Several can have the same
// name, such as init or a function for each operating system.
func differences(old, changed []declared) []Change {
	before := make(map[string][]declared)
	for _, one := range old {
		before[one.key] = append(before[one.key], one)
	}
	take := func(key string, fits func(declared) bool) (declared, bool) {
		at := slices.IndexFunc(before[key], fits)
		if at < 0 {
			return declared{}, false
		}
		found := before[key][at]
		before[key] = slices.Delete(before[key], at, at+1)
		return found, true
	}
	// A declaration that stays in its file comes before one that has moved.
	for _, sameFile := range []bool{true, false} {
		changed = slices.DeleteFunc(changed, func(one declared) bool {
			_, same := take(one.key, func(o declared) bool { return o.content == one.content && (!sameFile || o.File == one.File) })
			return same
		})
	}
	var all []Change
	for _, sameFile := range []bool{true, false} {
		changed = slices.DeleteFunc(changed, func(one declared) bool {
			from, found := take(one.key, func(o declared) bool { return !sameFile || o.File == one.File })
			if !found {
				return false
			}
			one.Kind = Changed
			if from.code == one.code {
				one.Kind = Commented
			} else if from.head != one.head && from.Head != one.Head {
				one.Before = from.Head
			}
			all = append(all, one.Change)
			return true
		})
	}
	for _, one := range changed {
		all = append(all, one.Change) // It is new.
	}
	for _, rest := range before {
		for _, one := range rest {
			one.Kind = Removed
			all = append(all, one.Change)
		}
	}
	slices.SortFunc(all, func(a, b Change) int {
		removed := func(c Change) int {
			if c.Kind == Removed {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(removed(a), removed(b)), cmp.Compare(a.File, b.File), cmp.Compare(a.First, b.First), slices.Compare(a.Names, b.Names))
	})
	return all
}
