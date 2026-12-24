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

	// similar reports that the answer has other names in place of these. Only a
	// module with the name is worth a remark then.
	similar bool
}

func (m missing) all() []string { return slices.Concat(m.queries, m.names, m.packages) }

func (m missing) without(found []string) missing {
	rest := func(arguments []string) []string {
		return slices.DeleteFunc(slices.Clone(arguments), func(argument string) bool { return slices.Contains(found, argument) })
	}
	return missing{queries: rest(m.queries), names: rest(m.names), packages: rest(m.packages), similar: m.similar}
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
	case "go_symbol_source":
		var absent []string
		for _, text := range answer.Texts {
			if _, rest, found := strings.Cut(text, notInSources); found {
				line, _, _ := strings.Cut(rest, ".\n")
				absent = append(absent, strings.Split(line, ", ")...)
			}
		}
		return missing{names: slices.DeleteFunc(plainNames(params.Symbols), func(name string) bool {
			return !answer.missing(name) && !slices.Contains(absent, name)
		})}
	}
	return missing{names: slices.DeleteFunc(plainNames([]string{params.Symbol, params.From}), func(name string) bool {
		return !says("no symbol "+name+" in the workspace") && !says("no function or method "+name+" in the workspace")
	})}
}

// elsewhere tells which modules of the checkout have what a call did not find.
type elsewhere struct {
	notes    map[string][]string // for each directory
	found    map[string]bool     // for each argument
	complete bool
}

// lookElsewhere reads the source files of other modules. It needs no
// registration of them and loads none.
func (v *View) lookElsewhere(ctx context.Context, directories []string, wanted missing) elsewhere {
	result := elsewhere{notes: make(map[string][]string), found: make(map[string]bool), complete: true}
	if len(wanted.all()) == 0 {
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, maxElsewhereTime)
	defer cancel()
	for _, directory := range directories {
		path, err := modulePath(ctx, directory)
		if errors.Is(err, fs.ErrNotExist) {
			continue // It has only a go.work file. Its modules have entries of their own.
		}
		if err != nil || path == "" {
			result.complete = false
			continue
		}
		module := Module{Path: path, Directory: directory, GoMod: filepath.Join(directory, "go.mod")}
		other := &View{Root: directory, Modules: []Module{module}, Build: v.Build, Filters: v.Filters, ExcludedRoots: v.ExcludedRoots, MaxFiles: v.MaxFiles}
		if err := other.lookUp(ctx, wanted, &result); err != nil {
			result.complete = false
		}
	}
	return result
}

func modulePath(ctx context.Context, directory string) (string, error) {
	root, err := safefs.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	content, _, err := safefs.ReadFile(ctx, root, "go.mod", maxGoModBytes)
	return modfile.ModulePath(content), errors.Join(err, root.Close())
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
			found := v.places(file.Path, content, wanted.names, imports{})
			mu.Lock()
			defer mu.Unlock()
			for name, list := range found {
				places[name] = append(places[name], list...)
			}
		})
	}
	if closeErr := tree.Close(); err == nil {
		err = closeErr
	}
	note := func(argument, text string, others int) {
		result.found[argument] = true
		if others != 0 {
			text += fmt.Sprintf(", and %d more", others)
		}
		result.notes[v.Root] = append(result.notes[v.Root], text)
	}
	for i, query := range wanted.queries {
		if found := matches[i]; len(found) != 0 {
			best := slices.MinFunc(found, compareMatches)
			note(query, fmt.Sprintf("%s (%s) %s", best.name, best.kind, v.position(best.file, best.line)), len(found)-1)
		}
	}
	for _, name := range wanted.names {
		if found := places[name]; len(found) != 0 {
			meant, _ := best(found, "", imports{})
			note(name, fmt.Sprintf("%s (%s) %s", meant[0].name, meant[0].kind, v.position(meant[0].path, meant[0].line(meant[0].at))), len(meant)-1)
		}
	}
	for _, importPath := range wanted.packages {
		if packages[importPath] {
			note(importPath, "package "+strconv.Quote(importPath), 0)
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
	case len(absent) == 0:
		return ""
	case !e.complete:
		return "goplsd could not search all files of these modules for " + strings.Join(absent, ", ") + ".\n"
	}
	return "Not found in their source files either: " + strings.Join(absent, ", ") + ".\n"
}
