package sourceview

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// The limits of the complete search for an agent.
const (
	maxMatches = 40
	maxQueries = 10 // in "Open|Close"
)

type symbol struct {
	name string // As in "Type.Field", without the package.
	kind string
	at   token.Pos
}

type match struct {
	symbol
	line                  int
	pkg, importPath, file string
	rank                  int
}

// search finds declarations whose names contain every word of the query. The
// complete search also accepts names that contain the letters with gaps.
func (v *View) search(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params callArguments
	if err := json.Unmarshal(arguments, &params); err != nil {
		return Answer{}, ErrNoAnswer
	}
	queries, tooMany := alternatives(params.Query)
	if len(queries) == 0 {
		return Answer{}, ErrNoAnswer
	}
	tree, err := v.files(ctx)
	if err != nil {
		return Answer{}, err
	}
	var mu sync.Mutex
	matches := make([][]match, len(queries))
	err = tree.each(ctx, func(file watch.GoFile, content []byte) {
		for i, query := range queries {
			if found := v.matches(file.Path, content, queryWords(query)); len(found) != 0 && v.selected(file.Path, content) {
				mu.Lock()
				matches[i] = append(matches[i], found...)
				mu.Unlock()
			}
		}
	})
	if closeErr := tree.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Answer{}, err
	}
	var text strings.Builder
	header, limit, withoutTests := " "+v.relativePaths(), max(5, maxMatches/len(queries)), false
	for i, query := range queries {
		listed := matches[i]
		if other := withoutTestFiles(query, params.IncludeTests, listed); len(other) != 0 && len(other) != len(listed) {
			listed, withoutTests = other, true
		}
		if len(queries) > 1 {
			text.WriteString(query + ": ")
		}
		text.WriteString(matchText(v, listed, query, header, limit))
		if len(listed) != 0 {
			header = "" // Once is enough.
		}
	}
	if len(tooMany) != 0 {
		fmt.Fprintf(&text, "Not searched, because one call takes %d names: %s\n", maxQueries, strings.Join(tooMany, ", "))
	}
	if withoutTests {
		text.WriteString("Left out: _test.go files. Set include_tests to search them.\n")
	}
	return Answer{Text: text.String(), CanMiss: tree.canMiss("declarations in dependencies and the standard library, and names that match the query only roughly")}, nil
}

// alternatives splits a query such as "Open|Close". Agents know this form from
// a text search. The second result has those above the limit of a call.
func alternatives(query string) (queries, tooMany []string) {
	for part := range strings.SplitSeq(strings.ReplaceAll(query, `\|`, "|"), "|") {
		if part = strings.TrimSpace(part); len(queryWords(part)) == 0 || slices.Contains(queries, part) || slices.Contains(tooMany, part) {
			continue
		}
		if len(queries) < maxQueries {
			queries = append(queries, part)
		} else {
			tooMany = append(tooMany, part)
		}
	}
	return queries, tooMany
}

// severalSymbols splits the symbol of a call as the engine does, and returns
// those that it looks up. It takes any text for a symbol.
func severalSymbols(symbol string) []string {
	var symbols []string
	for part := range strings.SplitSeq(strings.ReplaceAll(symbol, `\|`, "|"), "|") {
		if part = strings.TrimSpace(part); part != "" && !slices.Contains(symbols, part) {
			symbols = append(symbols, part)
		}
	}
	if len(symbols) == 0 {
		return []string{symbol}
	}
	return symbols[:min(len(symbols), maxQueries)]
}

// withoutTestFiles follows the rule of the complete search: an agent rarely
// looks for a test, and in many projects tests declare most of the names.
func withoutTestFiles(query string, includeTests bool, matches []match) []match {
	if includeTests || strings.Contains(strings.ToLower(query), "test") {
		return matches
	}
	return slices.DeleteFunc(slices.Clone(matches), func(entry match) bool { return isTest(entry.file) })
}

func queryWords(query string) (words []string) {
	for word := range strings.FieldsSeq(strings.ToLower(query)) {
		// The complete search gives these characters a meaning.
		if word = strings.TrimSuffix(strings.TrimLeft(word, "'^"), "$"); word != "" {
			words = append(words, word)
		}
	}
	return words
}

func (v *View) matches(file string, content []byte, words []string) []match {
	importPath, ok := v.importPath(filepath.Dir(file))
	if !ok {
		return nil
	}
	// Most files do not contain the words at all and need no parser.
	lowerPath, lower := strings.ToLower(importPath), bytes.ToLower(content)
	for _, word := range words {
		if !strings.Contains(lowerPath, word) && !bytes.Contains(lower, []byte(word[strings.LastIndexAny(word, "./")+1:])) {
			return nil
		}
	}
	set := token.NewFileSet()
	parsed := parseSyntax(set, file, content, 0)
	if parsed == nil {
		return nil
	}
	var found []match
	for _, declared := range symbols(parsed) {
		entry := match{symbol: declared, pkg: parsed.Name.Name, importPath: importPath, file: file}
		if entry.rank, ok = entry.score(words); ok {
			entry.line = set.PositionFor(declared.at, false).Line
			found = append(found, entry)
		}
	}
	return found
}

// score is lower for a better match. All words have to match.
func (m match) score(words []string) (int, bool) {
	member := strings.ToLower(m.name[strings.LastIndexByte(m.name, '.')+1:])
	name := strings.ToLower(m.name)
	full := strings.ToLower(m.importPath + "." + m.name)
	// The directory of a command is not named "main".
	qualified := strings.ToLower(m.pkg + "." + m.name)
	total := 0
	for _, word := range words {
		switch {
		case word == member || word == name || word == qualified || strings.HasSuffix(full, "/"+word) || full == word:
		case strings.HasPrefix(member, word) || strings.HasPrefix(name, word) || strings.Contains(word, ".") && strings.HasPrefix(qualified, word):
			total++
		case strings.Contains(member, word) || strings.Contains(name, word):
			total += 2
		case strings.Contains(full, word):
			total += 3
		default:
			return 0, false
		}
	}
	return total, true
}

// matchesMember reports whether a word is a part of the last name in
// "Type.Field".
func (m match) matchesMember(words []string) bool {
	member := strings.ToLower(m.name[strings.LastIndexByte(m.name, '.')+1:])
	return slices.ContainsFunc(words, func(word string) bool {
		return strings.Contains(member, word[strings.LastIndexAny(word, "./")+1:])
	})
}

func compareMatches(left, right match) int {
	order := func(flag bool) int {
		if flag {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(left.rank, right.rank),
		cmp.Compare(order(isTest(left.file)), order(isTest(right.file))),
		cmp.Compare(strings.Count(left.name, "."), strings.Count(right.name, ".")),
		cmp.Compare(len(left.name), len(right.name)),
		cmp.Compare(left.name, right.name),
		cmp.Compare(left.file, right.file),
	)
}

func matchText(v *View, matches []match, query, header string, limit int) string {
	if len(matches) == 0 {
		return "No symbols found.\n"
	}
	slices.SortFunc(matches, compareMatches)
	var text strings.Builder
	fmt.Fprintf(&text, "Symbols that contain the query, the best first.%s\n", header)
	for _, entry := range matches[:min(len(matches), limit)] {
		name := entry.name
		switch {
		case strings.Contains(query, "/"):
			name = entry.importPath + "." + name
		case strings.Contains(query, "."):
			name = entry.pkg + "." + name
		}
		fmt.Fprintf(&text, "\t%s (%s) %s\n", name, entry.kind, v.position(entry.file, entry.line))
	}
	if len(matches) > limit {
		fmt.Fprintf(&text, "Left out: %d more. A longer query or a package name, as in \"lib.Name\", finds them.\n", len(matches)-limit)
	}
	return text.String()
}

// symbols lists the package-level declarations, methods and fields of a file.
func symbols(file *ast.File) []symbol {
	var all []symbol
	add := func(name, kind string, at token.Pos) {
		if name != "_" {
			all = append(all, symbol{name: name, kind: kind, at: at})
		}
	}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if receiver := receiverName(decl); receiver != "" {
				add(receiver+"."+decl.Name.Name, "method", decl.Name.Pos())
			} else {
				add(decl.Name.Name, "function", decl.Name.Pos())
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					add(spec.Name.Name, typeKind(spec.Type), spec.Name.Pos())
					members(spec.Name.Name, spec.Type, add)
				case *ast.ValueSpec:
					kind := "variable"
					if decl.Tok == token.CONST {
						kind = "constant"
					}
					for _, name := range spec.Names {
						add(name.Name, kind, name.Pos())
					}
				}
			}
		}
	}
	return all
}

func typeKind(expression ast.Expr) string {
	switch expression.(type) {
	case *ast.StructType:
		return "struct"
	case *ast.InterfaceType:
		return "interface"
	}
	return "type"
}

func members(owner string, expression ast.Expr, add func(name, kind string, at token.Pos)) {
	switch expression := expression.(type) {
	case *ast.StructType:
		for _, field := range expression.Fields.List {
			for _, name := range field.Names {
				add(owner+"."+name.Name, "field", name.Pos())
				members(owner+"."+name.Name, field.Type, add)
			}
			if len(field.Names) == 0 {
				if name := baseName(field.Type); name != "" {
					add(owner+"."+name, "field", field.Type.Pos())
				}
			}
		}
	case *ast.InterfaceType:
		for _, method := range expression.Methods.List {
			for _, name := range method.Names {
				add(owner+"."+name.Name, "method", name.Pos())
			}
		}
	}
}

func receiverName(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return ""
	}
	return baseName(decl.Recv.List[0].Type)
}

// baseName returns the name of a type without its package, pointer and type
// arguments.
func baseName(expression ast.Expr) string {
	for {
		switch typed := expression.(type) {
		case *ast.StarExpr:
			expression = typed.X
		case *ast.ParenExpr:
			expression = typed.X
		case *ast.IndexExpr:
			expression = typed.X
		case *ast.IndexListExpr:
			expression = typed.X
		case *ast.SelectorExpr:
			return typed.Sel.Name
		case *ast.Ident:
			return typed.Name
		default:
			return ""
		}
	}
}
