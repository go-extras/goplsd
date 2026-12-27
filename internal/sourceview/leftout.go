package sourceview

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxLeftOutMatches  = 20
	maxLeftOutMentions = 40
	maxMentionedLines  = 8
)

// Digests has the content digests of the saved Go files and go.mod files of a
// workspace by absolute path.
type Digests map[string][sha256.Size]byte

// Read calls visit for those of the saved files that still have the observed
// content. The calls can come from several goroutines.
type Read func(ctx context.Context, paths []string, visit func(path string, content []byte)) error

// LeftOut knows the Go files that the build of a loaded workspace leaves out,
// because they are for another platform or need a build tag. The engine knows
// nothing about these files.
type LeftOut struct {
	view  *View
	files map[string]classified
	// complete is false if some files could not be read or classified.
	complete bool
}

type classified struct {
	digest [sha256.Size]byte
	out    *variant // A build that selects the file, if this one does not.
}

// Supplement is what LeftOut adds to an answer of the engine.
type Supplement struct {
	Text string
	// Partial replaces the answer about a file that the engine does not know.
	Partial *Answer
	// Replaces is set if Text takes the place of an error that misleads.
	Replaces bool

	// found has the names of the call that files outside the build declare, so
	// no other module has to be searched for them.
	found []string
}

// Complete reports whether all files are classified. An incomplete result is a
// good start for the next one.
func (l *LeftOut) Complete() bool { return l.complete }

// LeftOut classifies the Go files of a workspace. It reads only the files that
// previous, an earlier result for the same view, does not know. If the context
// ends first, the result has the files that are classified by then.
func (v *View) LeftOut(ctx context.Context, saved Digests, read Read, previous *LeftOut) (*LeftOut, error) {
	result := &LeftOut{view: v, files: make(map[string]classified)}
	nested := make(map[string]bool)
	for file := range saved {
		if directory := filepath.Dir(file); filepath.Base(file) == "go.mod" &&
			!slices.ContainsFunc(v.Modules, func(module Module) bool { return module.Directory == directory }) {
			nested[directory] = true
		}
	}
	var unknown []string
	for file, digest := range saved {
		if !v.packageFile(file) || v.inNestedModule(nested, file) {
			continue
		}
		if previous != nil && previous.files[file].digest == digest {
			result.files[file] = previous.files[file]
			continue
		}
		unknown = append(unknown, file)
	}
	slices.Sort(unknown)
	var mu sync.Mutex
	classifiedNow := 0
	err := read(ctx, unknown, func(file string, content []byte) {
		found := classified{digest: saved[file]}
		if !v.selected(file, content) {
			var err error
			if found.out, err = v.explain(ctx, file, content); err != nil {
				return
			}
		}
		mu.Lock()
		result.files[file] = found
		classifiedNow++
		mu.Unlock()
	})
	result.complete = err == nil && classifiedNow == len(unknown)
	return result, err
}

func (v *View) inNestedModule(nested map[string]bool, file string) bool {
	module, ok := v.module(filepath.Dir(file))
	if !ok || len(nested) == 0 {
		return false
	}
	for directory := filepath.Dir(file); directory != module.Directory && directory != filepath.Dir(directory); directory = filepath.Dir(directory) {
		if nested[directory] {
			return true
		}
	}
	return false
}

func (l *LeftOut) paths() (paths []string) {
	for file, found := range l.files {
		if found.out != nil {
			paths = append(paths, file)
		}
	}
	slices.Sort(paths)
	return paths
}

func (l *LeftOut) platform() string { return l.view.Build.GOOS + "/" + l.view.Build.GOARCH }

// selection tells how to select a file.
func (l *LeftOut) selection(file string) string {
	if out := l.files[file].out; out != nil && out.setting != "" {
		return "selected with " + out.setting
	}
	return "not selected by any known platform or tag"
}

type callArguments struct {
	Query        string   `json:"query"`
	File         string   `json:"file"`
	Files        []string `json:"files"`
	Symbol       string   `json:"symbol"`
	Symbols      []string `json:"symbols"`
	PackagePaths []string `json:"packagePaths"`
	Direction    string   `json:"direction"`
	From         string   `json:"from"`
	FromFile     string   `json:"from_file"`
	IncludeTests bool     `json:"include_tests"`
	Depth        int      `json:"depth"`
}

// resolve makes the paths absolute. Relative ones belong to the root of the
// view.
func (p *callArguments) resolve(v *View) {
	for _, file := range []*string{&p.File, &p.FromFile} {
		if *file != "" {
			*file = v.path(*file)
		}
	}
	for i, file := range p.Files {
		p.Files[i] = v.path(file)
	}
}

// Supplement tells what an answer of the engine leaves out, or what is wrong
// with a call that has no answer.
func (l *LeftOut) Supplement(ctx context.Context, read Read, tool string, arguments json.RawMessage, outcome Outcome) (Supplement, error) {
	var params callArguments
	if len(arguments) != 0 && json.Unmarshal(arguments, &params) != nil {
		return Supplement{}, nil
	}
	params.resolve(l.view)
	if tool == "go_symbol_references" {
		several := severalSymbols(params.Symbol)
		if len(several) > 1 {
			return l.eachSymbol(ctx, read, tool, params, several, outcome)
		}
		params.Symbol = several[0]
	}
	supplement, err := l.otherBuilds(ctx, read, tool, arguments, params, outcome)
	if err != nil || supplement.Partial != nil {
		return supplement, err
	}
	hint, err := l.hint(ctx, read, tool, params, outcome)
	hint, supplement.Replaces = outcome.replaces(hint)
	if err == nil && hint == "" {
		wanted := l.view.withImports(ctx, missingIn(tool, params, outcome), params).without(supplement.found)
		several := len(wanted.names) > 1
		hint, err = l.inOwners(ctx, read, wanted.without(slices.Collect(maps.Keys(outcome.instead()))), several)
	}
	supplement.Text += hint
	said := Outcome{Texts: append(slices.Clone(outcome.Texts), hint)}
	if tool == "go_workspace" {
		supplement.Text += l.view.otherModules(ctx, missing{})
		return supplement, err
	}
	wanted := l.view.withImports(ctx, missingIn(tool, params, said), params).without(supplement.found)
	if len(wanted.all()) != 0 || said.unknown() && len(supplement.found) == 0 {
		supplement.Text += l.view.otherModules(ctx, wanted)
	}
	return supplement, err
}

// eachSymbol is Supplement for a call about symbols such as "Open|Close". The
// answer of the engine has a part for each of them.
func (l *LeftOut) eachSymbol(ctx context.Context, read Read, tool string, params callArguments, several []string, outcome Outcome) (Supplement, error) {
	var all Supplement
	// These are the same for all symbols.
	aboutFile, leavesOut := l.fileHint(params.File), ""
	if l.files[params.File].out != nil {
		leavesOut = l.unknownFile(params.File)
	}
	for i, part := range outcome.split(several) {
		params.Symbol = several[i]
		supplement, err := l.otherBuilds(ctx, read, tool, nil, params, part)
		if err != nil {
			return all.upTo(i, several, err)
		}
		text, found := strings.CutPrefix(supplement.Text, leavesOut)
		if found && !strings.HasPrefix(all.Text, leavesOut) {
			all.Text += leavesOut
		}
		if text != "" {
			// Symbols of different packages can have the same name.
			all.Text += several[i] + ": " + text
		}
		all.found = append(all.found, supplement.found...)
		if aboutFile != "" {
			continue
		}
		hint, err := l.hint(ctx, read, tool, params, part)
		if err == nil && hint == "" {
			wanted := l.view.withImports(ctx, missingIn(tool, params, part), params).without(supplement.found)
			hint, err = l.inOwners(ctx, read, wanted.without(slices.Collect(maps.Keys(part.instead()))), false)
		}
		if err != nil {
			return all.upTo(i, several, err)
		}
		if hint != "" {
			all.Text += several[i] + ": " + hint
		}
	}
	if outcome.Failed {
		all.Text += aboutFile
	}
	params.Symbols = several
	wanted := l.view.withImports(ctx, missingIn(tool, params, outcome), params).without(all.found)
	if len(wanted.all()) != 0 {
		all.Text += l.view.otherModules(ctx, wanted)
	}
	return all, nil
}

// upTo returns the notes about the first symbols if the time ends before the
// others. An agent must not take the silence about these for an answer.
func (s Supplement) upTo(done int, symbols []string, err error) (Supplement, error) {
	if done == 0 {
		return Supplement{}, err
	}
	s.Text += "INCOMPLETE: the files outside the build were not checked for " + strings.Join(symbols[done:], ", ") + ".\n"
	return s, nil
}

func (l *LeftOut) otherBuilds(ctx context.Context, read Read, tool string, arguments json.RawMessage, params callArguments, outcome Outcome) (Supplement, error) {
	paths := l.paths()
	if len(paths) == 0 {
		return Supplement{}, nil
	}
	failed := outcome.Failed
	switch tool {
	case "go_symbol_references", "go_rename_symbol", "go_call_hierarchy":
		// The engine does not know a symbol that only these files declare.
		if outcome.unknown() && params.File == "" && params.FromFile == "" && params.Symbol != "" {
			var err error
			if params.File, err = l.declaration(ctx, read, params.Symbol, true); err != nil {
				return Supplement{}, err
			}
		}
		// The answer has the uses of another name. These files can have more.
		if instead := outcome.instead()[plainName(params.Symbol)]; len(instead) == 1 && l.files[params.File].out == nil {
			params.File, params.Symbol = "", instead[0]
		}
	}
	switch tool {
	case "go_workspace":
		return Supplement{Text: l.summary(paths)}, nil
	case "go_search":
		return l.searchAll(ctx, read, paths, params, outcome)
	case "go_package_api":
		return Supplement{Text: l.packages(paths, params.PackagePaths)}, nil
	case "go_file_context":
		if !failed || l.files[params.File].out == nil {
			return Supplement{}, nil
		}
		return l.fileContext(ctx, params.File, arguments)
	case "go_diagnostics":
		if !failed {
			return Supplement{}, nil
		}
		return Supplement{Text: l.diagnostics(params.Files)}, nil
	case "go_symbol_source":
		return l.source(ctx, read, paths, params, outcome)
	case "go_symbol_references", "go_rename_symbol":
		if l.files[params.File].out != nil {
			paths = slices.Sorted(maps.Keys(l.files))
		}
		return l.mentions(ctx, read, paths, params.File, params.Symbol, tool == "go_rename_symbol")
	case "go_call_hierarchy":
		if l.files[params.File].out == nil && l.files[params.FromFile].out != nil {
			params.File, params.Symbol = params.FromFile, params.From
		}
		// Only a list of callers looks complete without these files. The
		// engine has no answer at all about one of them.
		unknown := l.files[params.File].out != nil
		if !unknown && (failed || params.From != "" || params.Direction != "" && params.Direction != "callers") {
			return Supplement{}, nil
		}
		if unknown {
			paths = slices.Sorted(maps.Keys(l.files))
		}
		// Only other tests can use a function of a test file.
		if !params.IncludeTests && !isTest(params.File) {
			paths = slices.DeleteFunc(paths, isTest)
		}
		return l.mentions(ctx, read, paths, params.File, params.Symbol, false)
	}
	return Supplement{}, nil
}

func (l *LeftOut) summary(paths []string) string {
	counts := make(map[string]int)
	for _, file := range paths {
		counts[l.files[file].out.setting]++
	}
	settings := slices.SortedFunc(maps.Keys(counts), func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), strings.Compare(a, b))
	})
	var text strings.Builder
	fmt.Fprintf(&text, "The project is loaded for %s. This build leaves out %s:\n", l.platform(), countFiles(len(paths)))
	for i, setting := range settings {
		if i == 10 {
			fmt.Fprintf(&text, "\t... and %d more settings\n", len(settings)-i)
			break
		}
		if setting == "" {
			fmt.Fprintf(&text, "\t%d that no known platform or tag selects\n", counts[setting])
		} else {
			fmt.Fprintf(&text, "\t%d selected with %s\n", counts[setting], setting)
		}
	}
	text.WriteString("go_search also finds declarations in these files.\n")
	return text.String()
}

func countFiles(count int) string {
	if count == 1 {
		return "1 Go file"
	}
	return strconv.Itoa(count) + " Go files"
}

// searchAll searches each name of a query such as "Open|Close".
func (l *LeftOut) searchAll(ctx context.Context, read Read, paths []string, params callArguments, outcome Outcome) (Supplement, error) {
	queries, _ := alternatives(params.Query) // The engine names those that are too many.
	var all Supplement
	for _, query := range queries {
		params.Query = query
		prefix, empty := "", outcome.empty()
		if len(queries) > 1 {
			prefix, empty = query+": ", outcome.emptyFor(query)
		}
		text, matched, err := l.search(ctx, read, paths, params, empty)
		if err != nil {
			return Supplement{}, err
		}
		if text != "" {
			all.Text += prefix + text
		}
		if matched {
			all.found = append(all.found, query)
		}
	}
	return all, nil
}

func (l *LeftOut) search(ctx context.Context, read Read, paths []string, params callArguments, empty bool) (_ string, matched bool, _ error) {
	words := queryWords(params.Query)
	var mu sync.Mutex
	var matches []match
	if err := read(ctx, paths, func(file string, content []byte) {
		found := l.view.matches(file, content, words)
		mu.Lock()
		matches = append(matches, found...)
		mu.Unlock()
	}); err != nil {
		return "", false, err
	}
	tests := ""
	if other := withoutTestFiles(params.Query, params.IncludeTests, matches); len(other) != len(matches) && (len(other) != 0 || !empty) {
		matches, tests = other, "Of the files outside this build, _test.go files with matches are left out. Set include_tests to search them.\n"
	}
	// The name of a type also matches all its fields and methods.
	if own := slices.DeleteFunc(slices.Clone(matches), func(entry match) bool { return !entry.matchesMember(words) }); len(own) != 0 {
		matches = own
	}
	if len(matches) == 0 {
		if !empty {
			return tests, false, nil
		}
		return fmt.Sprintf("The %s that the build for %s leaves out have no match either.\n", countFiles(len(paths)), l.platform()), false, nil
	}
	slices.SortFunc(matches, compareMatches)
	var text strings.Builder
	fmt.Fprintf(&text, "Matches in files that the build for %s leaves out, found by name only. %s\n", l.platform(), l.view.relativePaths())
	for _, entry := range matches[:min(len(matches), maxLeftOutMatches)] {
		fmt.Fprintf(&text, "\t%s (%s) %s, %s\n", entry.name, entry.kind, l.view.position(entry.file, entry.line), l.selection(entry.file))
	}
	if len(matches) > maxLeftOutMatches {
		fmt.Fprintf(&text, "\t... and %d more\n", len(matches)-maxLeftOutMatches)
	}
	return text.String() + tests, true, nil
}

func (l *LeftOut) packages(paths, importPaths []string) string {
	var text strings.Builder
	for _, importPath := range importPaths {
		directory, ok := l.view.packageDirectory(importPath)
		if !ok {
			directory = l.view.argument(importPath)
		}
		for _, file := range paths {
			if filepath.Dir(file) == directory && !isTest(file) {
				fmt.Fprintf(&text, "\t%s, %s\n", l.view.short(file), l.selection(file))
			}
		}
	}
	if text.Len() == 0 {
		return ""
	}
	return fmt.Sprintf("The build for %s leaves out these files of the package. %s\n", l.platform(), l.view.relativePaths()) + text.String()
}

func (l *LeftOut) fileContext(ctx context.Context, file string, arguments json.RawMessage) (Supplement, error) {
	view := *l.view
	if l.files[file].out.setting == "" {
		return Supplement{Text: l.unknownFile(file)}, nil
	}
	view.Build = l.files[file].out.build
	answer, err := view.fileContext(ctx, arguments)
	if err != nil {
		return Supplement{Text: l.unknownFile(file)}, nil
	}
	answer.Text = l.unknownFile(file) + "The answer below is for that build.\n" + answer.Text
	return Supplement{Partial: &answer}, nil
}

func (l *LeftOut) unknownFile(file string) string {
	return fmt.Sprintf("The build for %s leaves out `%s`. It is %s.\n", l.platform(), file, l.selection(file))
}

func (l *LeftOut) diagnostics(files []string) string {
	var text strings.Builder
	for _, file := range files {
		out := l.files[file].out
		if out == nil {
			continue
		}
		text.WriteString(l.unknownFile(file))
		if setting := out.setting; setting != "" {
			environment, tags, tagged := strings.Cut(setting, "-tags=")
			if tagged {
				tags = "-tags=" + tags + " " // Without tags, it overrides those of GOFLAGS.
			}
			fmt.Fprintf(&text, "To check it, run `%sgo vet %s.` in `%s`.\n", environmentPrefix(environment), tags, filepath.Dir(file))
		}
	}
	if text.Len() != 0 {
		text.WriteString("Repeat the call without such files for the diagnostics of the others.\n")
	}
	return text.String()
}

func environmentPrefix(environment string) string {
	if environment = strings.TrimSpace(environment); environment == "" {
		return ""
	}
	return environment + " "
}

// mentions lists the candidates that contain the name of a symbol and can mean
// it: they are in the same package or import it. If the build leaves out the
// declaration itself, the candidates are files of the build as well.
func (l *LeftOut) mentions(ctx context.Context, read Read, candidates []string, file, name string, rename bool) (Supplement, error) {
	unknown := l.files[file].out != nil
	if !unknown && (file == "" || strings.Contains(name, ".")) {
		if len(candidates) == 0 {
			return Supplement{}, nil
		}
		declared, err := l.declaration(ctx, read, name, false)
		if err != nil {
			return Supplement{}, err
		}
		file = cmp.Or(declared, file)
	}
	asked := plainName(name)
	name = name[strings.LastIndexByte(name, '.')+1:]
	importPath, ok := l.view.importPath(filepath.Dir(file))
	if !ok || name == "" || file == "" {
		return Supplement{}, nil
	}
	var mu sync.Mutex
	lines := make(map[string][]int)
	if err := read(ctx, candidates, func(candidate string, content []byte) {
		if !bytes.Contains(content, []byte(name)) {
			return
		}
		if found := mentionedLines(candidate, content, name, importPath, filepath.Dir(candidate) == filepath.Dir(file)); len(found) != 0 {
			mu.Lock()
			lines[candidate] = found
			mu.Unlock()
		}
	}); err != nil {
		return Supplement{}, err
	}
	var text strings.Builder
	if unknown {
		text.WriteString(l.unknownFile(file))
	}
	if len(lines) == 0 {
		return Supplement{Text: text.String()}, nil
	}
	switch {
	case unknown:
		fmt.Fprintf(&text, "These files mention `%s`, found by name only. %s\n", name, l.view.relativePaths())
	case rename:
		fmt.Fprintf(&text, "INCOMPLETE: the build for %s leaves out these files, so the edits do not cover them. They mention `%s`, found by name only. %s\n", l.platform(), name, l.view.relativePaths())
	default:
		fmt.Fprintf(&text, "The build for %s also leaves out these files. They mention `%s`, found by name only. %s\n", l.platform(), name, l.view.relativePaths())
	}
	for i, candidate := range slices.Sorted(maps.Keys(lines)) {
		if i == maxLeftOutMentions {
			fmt.Fprintf(&text, "\t... and %d more files\n", len(lines)-i)
			break
		}
		numbers := make([]string, 0, maxMentionedLines+1)
		for _, line := range lines[candidate] {
			if len(numbers) == maxMentionedLines {
				numbers = append(numbers, "...")
				break
			}
			numbers = append(numbers, strconv.Itoa(line))
		}
		word := "line"
		if len(numbers) > 1 {
			word = "lines"
		}
		fmt.Fprintf(&text, "\t%s: %s %s", l.view.short(candidate), word, strings.Join(numbers, ", "))
		if l.files[candidate].out != nil {
			text.WriteString(" (" + l.selection(candidate) + ")")
		}
		text.WriteString("\n")
	}
	result := Supplement{Text: text.String()}
	if unknown {
		// The file can also only use a name of another module.
		declared, err := l.declares(ctx, read, file, asked)
		if err != nil {
			return Supplement{}, err
		}
		if declared {
			result.found = []string{asked}
		}
	}
	return result, nil
}

// declares reports whether the files that the build leaves out have what a name
// means in one of them.
func (l *LeftOut) declares(ctx context.Context, read Read, file, name string) (bool, error) {
	var used imports
	if err := read(ctx, []string{file}, func(_ string, content []byte) { used = importsOf(parse(file, content)) }); err != nil {
		return false, err
	}
	meanings := used.meanings([]string{name})
	var declared atomic.Bool
	err := read(ctx, l.paths(), func(candidate string, content []byte) {
		if slices.ContainsFunc(l.view.places(candidate, content, meanings)[name], func(p place) bool { return p.fit != fitMember && used.mean(name, file, p) }) {
			declared.Store(true)
		}
	})
	return declared.Load(), err
}

// declaration returns the file that declares a symbol such as "Type.Method" or
// "lib.Function", either in the build or in the files that it leaves out. It
// returns nothing if several packages have one.
func (l *LeftOut) declaration(ctx context.Context, read Read, name string, leftOut bool) (string, error) {
	member := []byte(name[strings.LastIndexByte(name, '.')+1:])
	var mu sync.Mutex
	found := make(map[string]string)
	err := read(ctx, slices.Sorted(maps.Keys(l.files)), func(file string, content []byte) {
		if (l.files[file].out != nil) != leftOut || !bytes.Contains(content, member) {
			return
		}
		dir := filepath.Dir(file)
		importPath, ok := l.view.importPath(dir)
		if !ok {
			return
		}
		syntax := parseSyntax(token.NewFileSet(), file, content, 0)
		if syntax == nil {
			return
		}
		for _, declared := range symbols(syntax) {
			if name == declared.name || name == syntax.Name.Name+"."+declared.name || name == importPath+"."+declared.name {
				mu.Lock()
				if found[dir] == "" || file < found[dir] {
					found[dir] = file
				}
				mu.Unlock()
				return
			}
		}
	})
	if err != nil || len(found) != 1 {
		return "", err
	}
	for _, file := range found {
		return file, nil
	}
	return "", nil
}

// mentionedLines returns the lines where a file names a symbol of a package. A
// file of another directory has to import the package.
func mentionedLines(file string, content []byte, name, importPath string, samePackage bool) (lines []int) {
	set := token.NewFileSet()
	syntax := parseSyntax(set, file, content, 0)
	if syntax == nil || !samePackage && !slices.ContainsFunc(syntax.Imports, func(spec *ast.ImportSpec) bool {
		return strings.Trim(spec.Path.Value, "\"`") == importPath
	}) {
		return nil
	}
	ast.Inspect(syntax, func(node ast.Node) bool {
		if identifier, ok := node.(*ast.Ident); ok && identifier.Name == name {
			lines = append(lines, set.PositionFor(identifier.Pos(), false).Line)
		}
		return true
	})
	slices.Sort(lines)
	return slices.Compact(lines)
}
