package sourceview

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxElsewhereTime  = 2 * time.Second // for all modules together
	maxElsewhereNames = 5               // of one module
	maxGoModBytes     = 1 << 20
)

// missing is what a call asked for and the project does not have.
type missing struct {
	queries  []string // of go_search
	names    []string // of symbols
	packages []string // import paths

	// used has the imports of the files that give a name its meaning. Both
	// ends of a path can have the same name in different files.
	used map[string][]imports

	// similar reports that the answer has other names in place of these. Only a
	// module with the name is worth a remark then.
	similar bool
}

func (m missing) all() []string { return slices.Concat(m.queries, m.names, m.packages) }

func (m missing) without(found []string) missing {
	rest := func(arguments []string) []string {
		return slices.DeleteFunc(slices.Clone(arguments), func(argument string) bool { return slices.Contains(found, argument) })
	}
	return missing{queries: rest(m.queries), names: rest(m.names), packages: rest(m.packages), used: m.used, similar: m.similar}
}

// withImports adds the imports of the files in params. Their paths are
// absolute. It reads no file that the session leaves out.
func (v *View) withImports(ctx context.Context, wanted missing, params callArguments) missing {
	if len(wanted.names) == 0 || params.File == "" && params.FromFile == "" {
		return wanted
	}
	ctx, cancel := context.WithTimeout(ctx, maxElsewhereTime)
	defer cancel()
	used, from := imports{unknown: true}, imports{unknown: true}
	if tree, err := v.files(ctx); err == nil {
		used, from = tree.imports(ctx, params.File), tree.imports(ctx, params.FromFile)
		if tree.Close() != nil {
			used.unknown, from.unknown = true, true
		}
	}
	wanted.used = make(map[string][]imports)
	for _, name := range wanted.names {
		if name == plainName(params.From) {
			wanted.used[name] = append(wanted.used[name], from)
		}
		if name == plainName(params.Symbol) || slices.Contains(plainNames(params.Symbols), name) {
			wanted.used[name] = append(wanted.used[name], used)
		}
	}
	return wanted
}

// meanings returns what each name can mean.
func (m missing) meanings() map[string][]string {
	meanings := make(map[string][]string)
	for _, name := range m.names {
		if meanings[name] = []string{name}; len(m.used[name]) != 0 {
			meanings[name] = nil
			for _, used := range m.used[name] {
				meanings[name] = append(meanings[name], used.expand(name))
			}
		}
	}
	return meanings
}

// imported returns the packages that a name can mean by their own name.
func (m missing) imported(name string) (paths []string) {
	for _, used := range m.used[name] {
		paths = append(paths, used.paths...)
	}
	return paths
}

// unclear reports whether a name can begin with a name that a file gives a
// package, and goplsd could not read that file.
func (m missing) unclear(name string) bool {
	return strings.Contains(name, ".") && slices.ContainsFunc(m.used[name], func(used imports) bool { return used.unknown })
}

// missingIn finds the arguments that an answer does not know.
func missingIn(tool string, params callArguments, answer Outcome) missing {
	says := func(text string) bool {
		return slices.ContainsFunc(answer.Texts, func(answered string) bool { return strings.Contains(answered, text) })
	}
	switch tool {
	case "go_search":
		queries, _ := alternatives(params.Query)
		if len(queries) > 1 {
			queries = slices.DeleteFunc(queries, func(query string) bool { return !answer.emptyFor(query) && !answer.roughFor(query) })
		} else if !answer.unknown() && !answer.roughFor("") {
			queries = nil
		}
		return missing{queries: queries, similar: !answer.unknown()}
	case "go_package_api":
		return missing{packages: slices.DeleteFunc(slices.Clone(params.PackagePaths), func(importPath string) bool {
			return !says(noPackage + " " + strconv.Quote(importPath) + ".")
		})}
	}
	var absent []string // from a partial answer
	for _, text := range answer.Texts {
		if _, rest, found := strings.Cut(text, notInSources); found {
			line, _, _ := strings.Cut(rest, ".\n")
			absent = append(absent, strings.Split(line, ", ")...)
		}
	}
	names := plainNames(append(append(severalSymbols(params.Symbol), params.From), params.Symbols...))
	names = slices.DeleteFunc(names, func(name string) bool {
		return !answer.missing(name) && !slices.Contains(absent, name) && !says("no function or method "+name+" in the workspace")
	})
	instead := answer.instead()
	return missing{names: names, similar: len(names) != 0 && !slices.ContainsFunc(names, func(name string) bool { return len(instead[name]) == 0 })}
}

// elsewhere tells which modules of the checkout have what a call did not find.
type elsewhere struct {
	notes    map[string][]string  // for each directory
	found    map[string]bool      // for each argument
	symbols  map[string][]finding // for each name
	complete bool
}

// finding is what a name means in one module.
type finding struct {
	directory string
	text      string
	imported  bool // by the file that gives the name its meaning
}

// lookElsewhere reads the source files of other modules. It needs no
// registration of them and loads none.
func (v *View) lookElsewhere(ctx context.Context, directories []string, wanted missing) elsewhere {
	result := elsewhere{notes: make(map[string][]string), found: make(map[string]bool), symbols: make(map[string][]finding), complete: !slices.ContainsFunc(wanted.names, wanted.unclear)}
	if len(wanted.all()) == 0 {
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, maxElsewhereTime)
	defer cancel()
	for _, directory := range directories {
		content, err := readIn(ctx, directory, "go.mod", maxGoModBytes)
		if errors.Is(err, fs.ErrNotExist) {
			continue // It has only a go.work file. Its modules have entries of their own.
		}
		path := modfile.ModulePath(content)
		if err != nil || path == "" {
			result.complete = false
			continue
		}
		module := Module{Path: path, Directory: directory, GoMod: filepath.Join(directory, "go.mod")}
		other := &View{Root: directory, Modules: []Module{module}, Build: v.Build, Filters: v.Filters, ExcludedRoots: v.ExcludedRoots, MaxFiles: v.MaxFiles}
		if watch.Within(v.Root, directory) {
			other.filterRoot = v.Root
		}
		if err := other.lookUp(ctx, wanted, &result); err != nil {
			result.complete = false
		}
	}
	for _, name := range wanted.names {
		found := result.symbols[name]
		// An import says which of the modules is meant.
		if imported := slices.DeleteFunc(slices.Clone(found), func(entry finding) bool { return !entry.imported }); len(imported) != 0 {
			found = imported
		}
		for _, entry := range found {
			result.note(entry.directory, name, entry.text)
		}
	}
	return result
}

func (e *elsewhere) note(directory, argument, text string) {
	e.found[argument] = true
	e.notes[directory] = append(e.notes[directory], text)
}

func andMore(text string, others int) string {
	if others == 0 {
		return text
	}
	return fmt.Sprintf("%s, and %d more", text, others)
}

func readIn(ctx context.Context, directory, name string, limit int64) ([]byte, error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	content, _, err := safefs.ReadFile(ctx, root, name, limit)
	return content, errors.Join(err, root.Close())
}

func (v *View) lookUp(ctx context.Context, wanted missing, result *elsewhere) error {
	tree, err := v.files(ctx)
	if err != nil {
		return err
	}
	matches := make([][]match, len(wanted.queries))
	places := make(map[string][]place)
	packages := make(map[string]bool)
	for _, file := range tree.Files {
		if importPath, ok := v.importPath(filepath.Dir(file.Path)); ok {
			packages[importPath] = true
		}
	}
	if len(wanted.queries)+len(wanted.names) != 0 {
		meanings := wanted.meanings()
		var mu sync.Mutex
		err = tree.each(ctx, func(file watch.GoFile, content []byte) {
			for i, query := range wanted.queries {
				words := queryWords(query)
				// A match of the path alone would name everything in a package.
				found := slices.DeleteFunc(v.matches(file.Path, content, words), func(entry match) bool { return !entry.matchesMember(words) })
				mu.Lock()
				matches[i] = append(matches[i], found...)
				mu.Unlock()
			}
			for name, found := range v.places(file.Path, content, meanings) {
				mu.Lock()
				places[name] = append(places[name], found...)
				mu.Unlock()
			}
		})
	}
	if closeErr := tree.Close(); err == nil {
		err = closeErr
	}
	for i, query := range wanted.queries {
		if found := matches[i]; len(found) != 0 {
			best := slices.MinFunc(found, compareMatches)
			result.note(v.Root, query, andMore(fmt.Sprintf("%s (%s) %s", best.name, best.kind, v.position(best.file, best.line)), len(found)-1))
		}
	}
	for _, name := range wanted.names {
		if found := places[name]; len(found) != 0 {
			imported := wanted.imported(name)
			meant, _ := best(found, "", imported)
			first := meant[0]
			result.symbols[name] = append(result.symbols[name], finding{
				directory: v.Root,
				text:      andMore(fmt.Sprintf("%s (%s) %s", first.name, first.kind, v.position(first.path, first.line(first.at))), len(meant)-1),
				imported:  first.fit == fitQualified && slices.Contains(imported, first.importPath),
			})
		}
	}
	for _, importPath := range wanted.packages {
		if packages[importPath] {
			result.note(v.Root, importPath, "package "+strconv.Quote(importPath))
		}
	}
	if err == nil && tree.unread.Load() {
		err = ErrNoAnswer
	}
	return err
}

// list writes modules with their notes. Those that have something come first.
func (e elsewhere) list(title string, directories []string) string {
	if len(directories) == 0 {
		return ""
	}
	slices.SortFunc(directories, func(a, b string) int {
		if with, without := len(e.notes[a]) != 0, len(e.notes[b]) != 0; with != without {
			if with {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	var text strings.Builder
	text.WriteString(title + "\n")
	for _, directory := range directories[:min(len(directories), maxHints)] {
		text.WriteString("\t" + directory + "\n")
		notes := e.notes[directory]
		for _, note := range notes[:min(len(notes), maxElsewhereNames)] {
			text.WriteString("\t\thas " + note + "\n")
		}
		if len(notes) > maxElsewhereNames {
			fmt.Fprintf(&text, "\t\t... and %d more\n", len(notes)-maxElsewhereNames)
		}
	}
	if len(directories) > maxHints {
		fmt.Fprintf(&text, "\t... and %d more\n", len(directories)-maxHints)
	}
	return text.String()
}

// rest tells what no module has.
func (e elsewhere) rest(wanted missing) string {
	absent := slices.DeleteFunc(wanted.all(), func(argument string) bool { return e.found[argument] })
	switch {
	case !e.complete && len(absent) != 0:
		return "goplsd could not search the whole checkout for " + strings.Join(absent, ", ") + ".\n"
	case !e.complete && len(e.notes) != 0:
		return "goplsd could not search the whole checkout.\n"
	case len(absent) == 0:
		return ""
	}
	return "No other module of the checkout has " + strings.Join(absent, " or ") + ".\n"
}
