package reminder

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxSymbols  = 10  // go_symbol_references takes no more
	maxInRange  = 200 // A longer range is a look around in the file.
	symbolTool  = "go_symbol_source"
	usesTool    = "go_symbol_references"
	searchTool  = "go_search"
	maxFileSize = 4 << 20
)

// lookup is a question about Go code that goplsd can answer.
type lookup struct {
	tool    string
	symbols []string
	file    string // absolute
	place   string // the file of a range of lines, which is the only symbol
	dir     string // the absolute path of a place in which the command searches
}

// goPlaces returns the paths of the Go files that the commands of a shell line
// name or search. They need not exist: a pattern such as store/*.go is in the
// module of store, too.
func goPlaces(commands []command) (places []string) {
	for _, command := range commands {
		name, arguments := program(&command)
		if isSearch(name) {
			if !command.input {
				places = append(places, parseSearch(name, arguments).goPlaces(command.dir)...)
			}
			continue
		}
		for _, argument := range arguments {
			if !argument.open && !strings.HasPrefix(argument.text, "-") && strings.HasSuffix(argument.text, ".go") {
				places = append(places, resolve(command.dir, filepath.FromSlash(argument.text)))
			}
		}
	}
	return places
}

// goPlaces returns the paths of a search in Go files. A text can also be in
// other files, so a search without a filter does not count.
func (s search) goPlaces(dir string) (places []string) {
	filtered := s.goType || slices.ContainsFunc(s.globs, isGoGlob)
	if filtered && len(s.paths) == 0 {
		return []string{dir}
	}
	for _, path := range s.paths {
		if !path.open && !strings.HasPrefix(path.text, ":") && (filtered || strings.HasSuffix(path.text, ".go")) {
			places = append(places, resolve(dir, filepath.FromSlash(path.text)))
		}
	}
	return places
}

func isGoGlob(glob string) bool {
	return !strings.HasPrefix(glob, "!") && strings.HasSuffix(glob, ".go")
}

func isSearch(program string) bool {
	return slices.Contains([]string{"grep", "egrep", "fgrep", "rg", "git grep"}, program)
}

// find returns the look-ups of a shell line in the order of its commands.
func find(ctx context.Context, commands []command) []lookup {
	var found []lookup
	for _, command := range commands {
		if command.input {
			continue // It filters the output of another command.
		}
		name, arguments := program(&command)
		var next lookup
		ok := false
		switch {
		case isSearch(name):
			next, ok = grepLookup(name, arguments, command.dir)
		case name == "sed":
			next, ok = sedLookup(ctx, arguments, command.dir)
		}
		if ok && !slices.ContainsFunc(found, func(other lookup) bool { return other.equal(next) }) {
			found = append(found, next)
		}
	}
	return found
}

func (l lookup) equal(other lookup) bool {
	return l.tool == other.tool && l.file == other.file && slices.Equal(l.symbols, other.symbols)
}

// program returns the name and the arguments of a command. For git, it moves the
// command to the directory of -C.
func program(c *command) (name string, arguments []word) {
	name, arguments = filepath.Base(c.words[0].text), c.words[1:]
	if name != "git" {
		return name, arguments
	}
	for len(arguments) >= 2 && arguments[0].text == "-C" {
		if c.dir = resolve(c.dir, arguments[1].text); arguments[1].open {
			c.dir = ""
		}
		arguments = arguments[2:]
	}
	if len(arguments) != 0 && arguments[0].text == "grep" {
		return "git grep", arguments[1:]
	}
	return name, arguments
}

// search is a call of grep or of a program with similar options.
type search struct {
	patterns []word
	paths    []word
	globs    []string
	extended bool // regular expressions with | and ( as operators
	fixed    bool
	invert   bool
	goType   bool
	noGoType bool
	unknown  bool // The patterns are in a file, or there are none.
}

func parseSearch(name string, arguments []word) search {
	s := search{extended: name == "rg" || name == "egrep", fixed: name == "fgrep"}
	withValue := "ABCefmdD"
	if name == "rg" {
		withValue = "ABCefgjmtTrEM"
	}
	positional := []word{}
	option := func(name string, value word) {
		switch name {
		case "e", "regexp":
			s.patterns = append(s.patterns, value)
		case "g", "glob", "include":
			s.globs = append(s.globs, value.text)
		case "t", "type":
			s.goType = s.goType || value.text == "go"
			s.noGoType = s.noGoType || value.text != "go"
		case "f", "file":
			s.unknown = true
		}
	}
	for i := 0; i < len(arguments); i++ {
		argument := arguments[i]
		text := argument.text
		next := func() word {
			if i++; i < len(arguments) {
				return arguments[i]
			}
			return word{}
		}
		switch {
		case text == "--":
			positional = append(positional, arguments[i+1:]...)
			i = len(arguments)
		case strings.HasPrefix(text, "--"):
			name, value, set := strings.Cut(text[2:], "=")
			switch name {
			case "extended-regexp", "perl-regexp":
				s.extended = true
			case "fixed-strings":
				s.fixed = true
			case "invert-match":
				s.invert = true
			case "files":
				s.unknown = true
			case "regexp", "file", "glob", "include", "type", "exclude", "exclude-dir", "after-context", "before-context", "context", "max-count":
				if set {
					option(name, word{value, argument.open})
				} else {
					option(name, next())
				}
			}
		case len(text) > 1 && text[0] == '-':
			for j := 1; j < len(text); j++ {
				letter := text[j]
				if strings.IndexByte(withValue, letter) >= 0 {
					if value := text[j+1:]; value != "" {
						option(string(letter), word{value, argument.open})
					} else {
						option(string(letter), next())
					}
					break
				}
				s.extended = s.extended || letter == 'E' || letter == 'P'
				s.fixed = s.fixed || letter == 'F'
				s.invert = s.invert || letter == 'v'
			}
		default:
			positional = append(positional, argument)
		}
	}
	if len(s.patterns) == 0 && !s.unknown && len(positional) != 0 {
		s.patterns, positional = positional[:1], positional[1:]
	}
	s.paths = positional
	return s
}

func grepLookup(name string, arguments []word, dir string) (lookup, bool) {
	s := parseSearch(name, arguments)
	if s.invert || s.unknown || len(s.patterns) == 0 {
		return lookup{}, false
	}
	goFiles, others, file := s.goType, s.noGoType, ""
	for _, glob := range s.globs {
		switch {
		case strings.HasPrefix(glob, "!"):
		case isGoGlob(glob):
			goFiles = true
		default:
			others = true
		}
	}
	var targets []string
	for _, path := range s.paths {
		text := path.text
		if path.open && !strings.HasPrefix(text, ":") {
			return lookup{}, false // Only the shell knows where it searches.
		}
		if strings.HasPrefix(text, ":") {
			continue // an exclusion of git
		}
		switch {
		case strings.HasSuffix(text, ".go"):
			goFiles = true
			if len(s.paths) == 1 && !strings.ContainsAny(text, "*?[{") {
				file = resolve(dir, text)
			}
		case len(filepath.Ext(text)) > 1:
			others = true
		}
		targets = append(targets, resolve(dir, text))
	}
	target := dir
	if len(targets) != 0 {
		target = targets[0]
		module := moduleOf(target)
		if slices.ContainsFunc(targets, func(other string) bool { return moduleOf(other) != module }) {
			return lookup{}, false // One call answers about one project.
		}
	}
	if others && !goFiles {
		return lookup{}, false
	}
	var declared, used []string
	general, partial, functions := false, false, true
	for _, pattern := range s.patterns {
		for _, part := range s.alternatives(pattern.text) {
			switch symbol, kind := s.meaning(part); kind {
			case declaration:
				declared = append(declared, symbol)
				functions = functions && strings.Contains(part, "func")
			case partOfName:
				declared = append(declared, symbol)
				partial = true
			case use:
				used = append(used, symbol)
			case anyDeclaration:
				general = true
			default:
				return lookup{}, false // It searches for something else, too.
			}
		}
	}
	if !goFiles && (len(used) != 0 || !functions) {
		return lookup{}, false // The name can be from another language.
	}
	switch {
	case partial && len(used) != 0:
		return lookup{}, false // No tool answers both.
	case partial && file == "" && (general || s.narrow()):
		return lookup{}, false
	case partial && file == "":
		return lookup{tool: searchTool, symbols: limit(declared), dir: target}, true
	case general || partial:
		if file == "" || len(used) != 0 {
			return lookup{}, false
		}
		return lookup{tool: symbolTool, file: file}, true
	case len(declared) != 0 && len(used) == 0:
		return lookup{tool: symbolTool, symbols: limit(declared), file: file, dir: target}, true
	case len(used) != 0 && file == "":
		return lookup{tool: usesTool, symbols: limit(append(declared, used...)), dir: target}, true
	}
	return lookup{}, false
}

// narrow reports whether the search leaves out some Go files. A search for a
// part of a name cannot do that.
func (s search) narrow() bool {
	return slices.ContainsFunc(s.globs, func(glob string) bool { return glob != "*.go" && glob != "**/*.go" })
}

func limit(symbols []string) []string {
	var unique []string
	for _, symbol := range symbols {
		if !slices.Contains(unique, symbol) && len(unique) < maxSymbols {
			unique = append(unique, symbol)
		}
	}
	return unique
}

// alternatives splits a pattern such as Open\|Close.
func (s search) alternatives(pattern string) []string {
	if s.fixed {
		return []string{pattern}
	}
	var parts []string
	start, depth := 0, 0
	for i := 0; i < len(pattern); i++ {
		operator := s.extended
		at := i
		if pattern[i] == '\\' {
			if i++; i == len(pattern) {
				break
			}
			operator = !s.extended
		}
		if !operator {
			continue
		}
		switch pattern[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '|':
			if depth == 0 {
				parts = append(parts, pattern[start:at])
				start = i + 1
			}
		}
	}
	return append(parts, pattern[start:])
}

type meaning int

const (
	other meaning = iota
	declaration
	anyDeclaration
	partOfName
	use
)

const identifier = `[\pL_][\pL\pN_]*`

var (
	anyDeclarationForm = regexp.MustCompile(`^\^\x00?(?:(?:func|type|var|const)(?:\\?\|)?)+\x00?\s*[(\x00]?$`)
	functionForm       = regexp.MustCompile(`^\^?\s*func\s*(?:\(([^()]*)\)\s*)?(` + identifier + `)\s*([(\[].*)?$`)
	endOfWord          = regexp.MustCompile(`\\[b>]$`)
	partOfNameForm     = regexp.MustCompile(`^\^?\s*func\s*(?:\\?\()?(?:\.|\\w)[*+](` + identifier + `)(?:(?:\.|\\w)[*+])?$`)
	methodForm         = regexp.MustCompile(`^\)\s*(` + identifier + `)\(.*$`)
	declaredForm       = regexp.MustCompile(`^\^?\s*(?:type|var|const)\s+(` + identifier + `)(?:\s.*)?$`)
	useForm            = regexp.MustCompile(`^\.?((?:` + identifier + `\.){0,2}` + identifier + `)[({:]?$`)
	receiverForm       = regexp.MustCompile(`(` + identifier + `)(?:\[.*\])?$`)
)

// testPrefixes begin the names of the functions that go test runs. A search for
// one of them wants all these functions.
var testPrefixes = []string{"Test", "Benchmark", "Fuzz", "Example"}

// meaning tells which symbol a part of a pattern searches.
func (s search) meaning(part string) (string, meaning) {
	if match := partOfNameForm.FindStringSubmatch(part); match != nil && !s.fixed {
		return match[1], partOfName
	}
	text := s.literal(part)
	if anyDeclarationForm.MatchString(text) {
		return "", anyDeclaration
	}
	if match := functionForm.FindStringSubmatch(text); match != nil {
		if receiver := receiverForm.FindStringSubmatch(strings.TrimSpace(match[1])); receiver != nil {
			return receiver[1] + "." + match[2], declaration
		}
		// A search for "func Example(" wants the function with this name.
		if slices.Contains(testPrefixes, match[2]) && match[3] == "" && !endOfWord.MatchString(part) {
			return "", anyDeclaration
		}
		return match[2], declaration
	}
	if match := methodForm.FindStringSubmatch(text); match != nil {
		return match[1], declaration
	}
	if match := declaredForm.FindStringSubmatch(text); match != nil {
		return match[1], declaration
	}
	if match := useForm.FindStringSubmatch(text); match != nil && looksLikeGo(match[1]) {
		return match[1], use
	}
	return "", other
}

// literal removes the operators of a regular expression that do not change
// which name it finds.
func (s search) literal(part string) string {
	if s.fixed {
		return part
	}
	for _, operator := range []string{`\b`, `\<`, `\>`} {
		part = strings.ReplaceAll(part, operator, "")
	}
	part = strings.TrimSuffix(part, "$")
	for _, any := range []string{`[^)]*`, `[^(]*`, `.*`, `.+`, `\w*`, `\w+`} {
		part = strings.ReplaceAll(part, any, " ")
	}
	part = strings.ReplaceAll(part, `\s*`, " ")
	part = strings.ReplaceAll(part, `\s+`, " ")
	part = strings.ReplaceAll(part, `\s`, " ")
	// What is left of the operators finds more than one name. A zero byte is
	// no part of any form below.
	if s.extended {
		return strings.NewReplacer(`\(`, "(", `\)`, ")", `\*`, "*", `\.`, ".", `\[`, "[", `\{`, "{",
			"(", "\x00", ")", "\x00", "*", "\x00", "[", "\x00", "{", "\x00", "?", "\x00", "+", "\x00").Replace(part)
	}
	return strings.NewReplacer(`\*`, "*", `\.`, ".", `\[`, "[", `\{`, "\x00", `\(`, "\x00", `\)`, "\x00", `\?`, "\x00", `\+`, "\x00", "[", "\x00").Replace(part)
}

// looksLikeGo reports whether a name is probably one of a Go symbol, and not a
// word of a text, a key or a constant of another language.
func looksLikeGo(name string) bool {
	last := name[strings.LastIndexByte(name, '.')+1:]
	if len(last) < 4 || strings.Contains(last, "_") {
		return false
	}
	upper, lower := false, false
	for _, r := range last {
		upper = upper || unicode.IsUpper(r)
		lower = lower || unicode.IsLower(r)
	}
	return upper && lower
}

func isIdentifier(name string) bool { return token.IsIdentifier(name) }

var rangeForm = regexp.MustCompile(`^(\d+),(\d+)p$`)

// sedLookup is about the declarations in a range of lines.
func sedLookup(ctx context.Context, arguments []word, dir string) (lookup, bool) {
	if len(arguments) != 3 || arguments[0].text != "-n" || arguments[1].open || arguments[2].open || !strings.HasSuffix(arguments[2].text, ".go") {
		return lookup{}, false
	}
	match := rangeForm.FindStringSubmatch(arguments[1].text)
	file := resolve(dir, arguments[2].text)
	if match == nil || moduleOf(file) == "" {
		return lookup{}, false
	}
	first, errFirst := strconv.Atoi(match[1])
	last, errLast := strconv.Atoi(match[2])
	if errFirst != nil || errLast != nil {
		return lookup{}, false
	}
	if first == 1 || last < first || last-first >= maxInRange || !declaredIn(ctx, file, first, last) {
		return lookup{}, false
	}
	return lookup{tool: symbolTool, symbols: []string{fmt.Sprintf("%s:%d-%d", file, first, last)}, place: file}, true
}

// declaredIn reports whether a range of lines has a part of a declaration
// other than the imports. It is false if the file cannot be read.
func declaredIn(ctx context.Context, file string, first, last int) bool {
	content, err := readSource(ctx, file)
	if err != nil {
		return false
	}
	set := token.NewFileSet()
	syntax, err := parser.ParseFile(set, file, content, parser.SkipObjectResolution)
	if syntax == nil || err != nil && len(syntax.Decls) == 0 {
		return false // An agent often reads a file that it is still editing.
	}
	return slices.ContainsFunc(syntax.Decls, func(decl ast.Decl) bool {
		if group, ok := decl.(*ast.GenDecl); ok && group.Tok == token.IMPORT {
			return false
		}
		return set.Position(decl.Pos()).Line <= last && set.Position(decl.End()).Line >= first
	})
}
