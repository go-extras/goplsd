package sourceview

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/watch"
)

const (
	// Longer answers do not fit into the context of an agent.
	maxAnswerBytes = 1 << 20
	moreOmitted    = "The rest is omitted, because the answer is too long.\n"
	// maxPackageBytes bounds the memory for one package. A larger one waits for
	// the loaded project.
	maxPackageBytes = 64 << 20
)

// add appends a part of an answer if there is room for it.
func add(text *strings.Builder, part string) bool {
	if text.Len()+len(part) > maxAnswerBytes {
		text.WriteString(moreOmitted)
		return false
	}
	text.WriteString(part)
	return true
}

func (v *View) workspace(_ context.Context, arguments json.RawMessage) (Answer, error) {
	var params struct {
		Dir string `json:"dir"`
	}
	if err := json.Unmarshal(arguments, &params); err != nil || len(v.Modules) == 0 ||
		params.Dir != "" && filepath.Clean(watch.ArgumentPath(v.Root, params.Dir)) != v.Root {
		return Answer{}, ErrNoAnswer
	}
	var text strings.Builder
	if v.WorkspaceFile != "" {
		fmt.Fprintf(&text, "The `%s` directory is in the go workspace defined by `%s`, with the following main modules:\n", v.Root, v.WorkspaceFile)
	} else {
		fmt.Fprintf(&text, "The `%s` directory uses Go modules, with the following main modules:\n", v.Root)
	}
	for _, module := range v.Modules {
		fmt.Fprintf(&text, "\t%s (module %s)\n", module.GoMod, module.Path)
	}
	return Answer{Text: text.String(), CanMiss: "problems that appear only when the packages are loaded"}, nil
}

// sourceFile is a parsed file of the workspace.
type sourceFile struct {
	path    string
	content []byte
	set     *token.FileSet
	syntax  *ast.File
}

// directory parses the selected files in one directory, with or without tests.
func (v *View) directory(ctx context.Context, tree *sources, directory string, tests bool) []*sourceFile {
	var parsed []*sourceFile
	var size int
	for _, file := range tree.Files {
		if filepath.Dir(file.Path) != directory || isTest(file.Path) && !tests {
			continue
		}
		if source := v.parse(ctx, tree, file); source != nil {
			parsed = append(parsed, source)
			if size += len(source.content); size > maxPackageBytes {
				tree.large[directory] = true
				return nil
			}
		}
	}
	return parsed
}

// imported returns the files of the package that an import path names. If the
// clauses of the files disagree, the most frequent name wins.
func (v *View) imported(ctx context.Context, tree *sources, importPath string) []*sourceFile {
	directory, ok := v.packageDirectory(importPath)
	if !ok {
		return nil
	}
	files := v.directory(ctx, tree, directory, false)
	names := make(map[string]int)
	for _, file := range files {
		names[file.syntax.Name.Name]++
	}
	name := ""
	for candidate, count := range names {
		if count > names[name] || count == names[name] && candidate < name {
			name = candidate
		}
	}
	return slices.DeleteFunc(files, func(file *sourceFile) bool { return file.syntax.Name.Name != name })
}

func (v *View) parse(ctx context.Context, tree *sources, file watch.GoFile) *sourceFile {
	content, ok := tree.read(ctx, file)
	if !ok || !v.selected(file.Path, content) {
		return nil
	}
	return parse(file.Path, content)
}

func parse(name string, content []byte) *sourceFile {
	set := token.NewFileSet()
	syntax := parseSyntax(set, name, content, parser.ParseComments)
	if syntax == nil {
		return nil
	}
	return &sourceFile{path: name, content: content, set: set, syntax: syntax}
}

// parseSyntax returns nil only for a file without a package clause. The part
// of a file before a syntax error is useful while somebody edits it.
func parseSyntax(set *token.FileSet, name string, content []byte, mode parser.Mode) *ast.File {
	syntax, err := parser.ParseFile(set, name, content, mode|parser.SkipObjectResolution)
	if err != nil && (syntax == nil || syntax.Name == nil || syntax.Name.Name == "") {
		return nil
	}
	return syntax
}

// text returns the source between two positions. A tree with syntax errors
// can have positions outside the file.
func (f *sourceFile) text(from, to token.Pos) string {
	file := f.set.File(f.syntax.FileStart)
	if !from.IsValid() || !to.IsValid() {
		return ""
	}
	start, end := file.Offset(from), file.Offset(to)
	if start > end || end > len(f.content) {
		return ""
	}
	return string(f.content[start:end])
}

func (v *View) packageAPI(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params struct {
		PackagePaths []string `json:"packagePaths"`
	}
	if err := json.Unmarshal(arguments, &params); err != nil || len(params.PackagePaths) == 0 {
		return Answer{}, ErrNoAnswer
	}
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	var text strings.Builder
	var missing, large []string
	tooLarge := func(importPath string) bool {
		directory, ok := v.packageDirectory(importPath)
		return ok && tree.large[directory]
	}
packages:
	for _, importPath := range params.PackagePaths {
		files := v.imported(ctx, tree, importPath)
		if len(files) == 0 && !tooLarge(importPath) {
			// An agent often knows only the directory.
			if known, ok := v.importPath(v.argument(importPath)); ok {
				if files = v.imported(ctx, tree, known); len(files) != 0 || tooLarge(known) {
					importPath = known
				}
			}
		}
		if tooLarge(importPath) {
			large = append(large, importPath)
			continue
		}
		if len(files) == 0 {
			missing = append(missing, importPath)
			continue
		}
		fmt.Fprintf(&text, "%q (package %s)\n", importPath, files[0].syntax.Name.Name)
		for _, file := range files {
			if !add(&text, fmt.Sprintf("%s:\n```go\n%s```\n\n", filepath.Base(file.path), file.exported())) {
				break packages
			}
		}
	}
	if err := tree.Close(); err != nil {
		return Answer{}, err
	}
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}
	if text.Len() == 0 {
		return Answer{}, ErrNoAnswer
	}
	if len(missing) != 0 {
		fmt.Fprintf(&text, "Not found in the source files of the workspace: %s.\n", strings.Join(missing, ", "))
	}
	if len(large) != 0 {
		fmt.Fprintf(&text, "Too large to show before the project is loaded: %s.\n", strings.Join(large, ", "))
	}
	return Answer{Text: text.String(), CanMiss: tree.canMiss("packages outside the workspace, such as dependencies and the standard library, and generated cgo files")}, nil
}

func (v *View) packageDirectory(importPath string) (string, bool) {
	best := Module{}
	for _, module := range v.Modules {
		if (importPath == module.Path || strings.HasPrefix(importPath, module.Path+"/")) && len(module.Path) > len(best.Path) {
			best = module
		}
	}
	if best.Path == "" {
		return "", false
	}
	return filepath.Join(best.Directory, filepath.FromSlash(strings.TrimPrefix(importPath, best.Path))), true
}

// exported prints the package clause, the imports and the exported
// declarations of a file, without the bodies of functions.
func (f *sourceFile) exported() string {
	end := f.syntax.FileEnd
	for _, decl := range f.syntax.Decls {
		if general, ok := decl.(*ast.GenDecl); ok && general.Tok == token.IMPORT {
			continue
		}
		end = declarationStart(decl)
		break
	}
	start := f.syntax.FileStart
	// A license at the top is not a part of the documentation.
	if comments := f.syntax.Comments; len(comments) != 0 && comments[0].End() < f.syntax.Package && comments[0] != f.syntax.Doc &&
		strings.Contains(strings.ToLower(comments[0].Text()), "copyright") {
		start = comments[0].End()
	}
	return strings.TrimSpace(f.text(start, end)) + "\n\n" + f.declarations(ast.IsExported, false)
}

func declarationStart(decl ast.Decl) token.Pos {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Doc != nil {
			return decl.Doc.Pos()
		}
	case *ast.GenDecl:
		if decl.Doc != nil {
			return decl.Doc.Pos()
		}
	}
	return decl.Pos()
}

// declarations prints the package-level declarations with a wanted name. A
// method is printed if both its own name and the type are wanted. A group is
// printed with its other members if whole is set.
func (f *sourceFile) declarations(wanted func(string) bool, whole bool) string {
	var text strings.Builder
	for _, decl := range f.syntax.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if !wanted(decl.Name.Name) || decl.Recv != nil && !wanted(receiverName(decl)) {
				continue
			}
			text.WriteString(f.text(declarationStart(decl), decl.Type.End()) + "\n\n")
		case *ast.GenDecl:
			var specs []string
			for _, spec := range decl.Specs {
				if source := f.specification(spec, wanted); source != "" {
					specs = append(specs, source)
				}
			}
			if len(specs) == 0 {
				continue
			}
			if whole {
				text.WriteString(f.text(declarationStart(decl), decl.End()) + "\n\n")
				continue
			}
			if decl.Doc != nil {
				text.WriteString(f.text(decl.Doc.Pos(), decl.Doc.End()) + "\n")
			}
			if decl.Lparen.IsValid() {
				fmt.Fprintf(&text, "%s (\n\t%s\n)\n\n", decl.Tok, strings.Join(specs, "\n\t"))
			} else {
				fmt.Fprintf(&text, "%s %s\n\n", decl.Tok, specs[0])
			}
		}
	}
	return text.String()
}

func (f *sourceFile) specification(spec ast.Spec, wanted func(string) bool) string {
	var doc, comment *ast.CommentGroup
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		if !wanted(spec.Name.Name) {
			return ""
		}
		doc, comment = spec.Doc, spec.Comment
	case *ast.ValueSpec:
		if !slices.ContainsFunc(spec.Names, func(name *ast.Ident) bool { return wanted(name.Name) }) {
			return ""
		}
		doc, comment = spec.Doc, spec.Comment
	default:
		return ""
	}
	start, end := spec.Pos(), spec.End()
	if doc != nil {
		start = doc.Pos()
	}
	if comment != nil {
		end = comment.End()
	}
	return f.text(start, end)
}

// fileContext shows the package-level declarations that a file uses from
// other files of the workspace. Without types, it cannot tell which methods
// and fields the file uses.
func (v *View) fileContext(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params struct {
		File string `json:"file"`
	}
	if err := json.Unmarshal(arguments, &params); err != nil || params.File == "" {
		return Answer{}, ErrNoAnswer
	}
	params.File = watch.ArgumentPath(v.Root, params.File)
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	text := v.fileText(ctx, tree, params.File)
	if err := tree.Close(); err != nil {
		return Answer{}, err
	}
	if err := ctx.Err(); err != nil {
		return Answer{}, err
	}
	if text == "" {
		return Answer{}, ErrNoAnswer
	}
	return Answer{Text: text, CanMiss: tree.canMiss("methods and fields that the file uses, and the declarations of dependencies and the standard library")}, nil
}

func (v *View) fileText(ctx context.Context, tree *sources, name string) string {
	index := slices.IndexFunc(tree.Files, func(file watch.GoFile) bool { return file.Path == filepath.Clean(name) })
	if index < 0 {
		// The module can have another name on the way to the same directory.
		physical, err := filepath.EvalSymlinks(name)
		if err != nil {
			return ""
		}
		index = slices.IndexFunc(tree.Files, func(file watch.GoFile) bool { return file.Path == physical })
	}
	if index < 0 {
		return ""
	}
	directory := filepath.Dir(tree.Files[index].Path)
	importPath, ok := v.importPath(directory)
	file := v.parse(ctx, tree, tree.Files[index])
	if !ok || file == nil {
		return ""
	}
	var text strings.Builder
	fmt.Fprintf(&text, "File `%s` is in package %q.\n", name, importPath)
	fmt.Fprintf(&text, "It uses these declarations from other files. %s\n", v.relativePaths())
	used, qualified := references(file.syntax)
	// The file can belong to an external test package of the same directory.
	for _, other := range v.directory(ctx, tree, directory, isTest(file.path)) {
		if other.path != file.path && other.syntax.Name.Name == file.syntax.Name.Name &&
			!add(&text, other.referenced(v, importPath, func(name string) bool { return used[name] }, true)) {
			return text.String()
		}
	}
	var outside []string
	for _, spec := range file.syntax.Imports {
		imported := strings.Trim(spec.Path.Value, "\"`")
		files := v.imported(ctx, tree, imported)
		local := defaultName(imported)
		if len(files) != 0 {
			local = files[0].syntax.Name.Name
		}
		if spec.Name != nil {
			local = spec.Name.Name
		}
		names := qualified[local]
		wanted := func(name string) bool { return names[name] }
		if local == "." {
			wanted = func(name string) bool { return used[name] && ast.IsExported(name) }
		}
		for _, other := range files {
			if !add(&text, other.referenced(v, imported, wanted, false)) {
				return text.String()
			}
		}
		if len(files) == 0 && len(names) != 0 {
			outside = append(outside, fmt.Sprintf("\t%s: %s\n", imported, strings.Join(sortedNames(names), ", ")))
		}
	}
	if len(outside) != 0 {
		add(&text, "Names used from packages outside the workspace:\n"+strings.Join(outside, ""))
	}
	return text.String()
}

// referenced prints the wanted declarations under the name of the file. Like
// the complete answer, it has whole groups only from the package of the reader.
func (f *sourceFile) referenced(v *View, importPath string, wanted func(string) bool, whole bool) string {
	declared := f.declarations(wanted, whole)
	if declared == "" {
		return ""
	}
	return fmt.Sprintf("Referenced declarations from %s (package %q):\n```go\n%s```\n\n", v.short(f.path), importPath, declared)
}

// references collects the plain names in a file and the names behind each
// qualifier. Local variables can hide a package-level name, so the result can
// contain more than the file really uses.
func references(file *ast.File) (plain map[string]bool, qualified map[string]map[string]bool) {
	plain, qualified = make(map[string]bool), make(map[string]map[string]bool)
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.SelectorExpr:
			if qualifier, ok := node.X.(*ast.Ident); ok {
				if qualified[qualifier.Name] == nil {
					qualified[qualifier.Name] = make(map[string]bool)
				}
				qualified[qualifier.Name][node.Sel.Name] = true
			}
			ast.Inspect(node.X, visit)
			return false
		case *ast.ImportSpec:
			return false
		case *ast.Ident:
			plain[node.Name] = true
		}
		return true
	}
	ast.Inspect(file, visit)
	for _, declared := range symbols(file) {
		delete(plain, declared.name)
	}
	return plain, qualified
}

var majorVersion = regexp.MustCompile(`^v[0-9]+$`)

// defaultName guesses the name of a package that is not in the workspace.
func defaultName(importPath string) string {
	name := path.Base(importPath)
	if majorVersion.MatchString(name) {
		name = path.Base(path.Dir(importPath))
	}
	if before, _, ok := strings.Cut(name, ".v"); ok {
		name = before
	}
	name = strings.TrimPrefix(name, "go-")
	return name[strings.LastIndexByte(name, '-')+1:]
}

func sortedNames(names map[string]bool) []string {
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	return sorted
}
