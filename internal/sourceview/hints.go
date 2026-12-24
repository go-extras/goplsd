package sourceview

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

// maxHints bounds the names that a hint lists.
const maxHints = 10

// Outcome is the answer of the engine to a call.
type Outcome struct {
	Failed bool
	Texts  []string
}

// empty reports whether a search has found nothing.
func (o Outcome) empty() bool {
	return slices.ContainsFunc(o.Texts, func(text string) bool { return strings.HasPrefix(text, "No symbols found") })
}

// emptyFor reports whether a search has found nothing for one of its names.
func (o Outcome) emptyFor(query string) bool {
	return slices.ContainsFunc(o.Texts, func(text string) bool { return strings.Contains("\n"+text, "\n"+query+": No symbols found") })
}

// roughFor reports whether a search has only found similar names. An empty
// query stands for the only one of the call.
func (o Outcome) roughFor(query string) bool {
	const none = "No symbol contains the query"
	return slices.ContainsFunc(o.Texts, func(text string) bool {
		if query == "" {
			return strings.HasPrefix(text, none)
		}
		return strings.Contains("\n"+text, "\n"+query+": "+none)
	})
}

// missing reports whether the engine does not know one of the symbols.
func (o Outcome) missing(name string) bool {
	return slices.ContainsFunc(o.Texts, func(text string) bool { return strings.Contains(text, "no symbol "+name+" in the workspace") })
}

// split returns the answer for each symbol of a call. The engine puts the
// symbol before its part. An error of the whole call belongs to all of them.
func (o Outcome) split(symbols []string) []Outcome {
	text := "\n" + strings.Join(o.Texts, "\n")
	parts := make([]Outcome, len(symbols))
	for i, symbol := range symbols {
		_, part, found := strings.Cut(text, "\n"+symbol+": ")
		if !found {
			parts[i] = o
			continue
		}
		if i+1 < len(symbols) {
			part, _, _ = strings.Cut(part, "\n"+symbols[i+1]+": ")
		}
		parts[i] = Outcome{Texts: []string{part}, Failed: !strings.HasPrefix(part, "References: ") && !strings.HasPrefix(part, "The object has ")}
	}
	return parts
}

// notInSources begins the end of a partial answer that lacks some names.
const notInSources = "Not found in the source files of the workspace: "

const noPackage = "Neither the project nor its dependencies have a package"

// unknown reports whether an answer says that the project does not have
// something. Another module of the checkout can have it.
func (o Outcome) unknown() bool {
	return slices.ContainsFunc(o.Texts, func(text string) bool {
		return strings.Contains(text, "No symbols found") || strings.Contains(text, noPackage) || strings.Contains(text, notInSources) ||
			strings.Contains(text, " in the workspace") && (strings.Contains(text, "no symbol ") || strings.Contains(text, "no function or method "))
	})
}

// otherModules lists the modules of the checkout that are not in the view, and
// says which of them have what the call did not find.
func (v *View) otherModules(ctx context.Context, wanted missing) string {
	modules, listed := workspace.Modules(ctx, cmp.Or(workspace.CheckoutOf(v.Root), v.Root))
	var others, unused, foreign []string
	for _, directory := range modules {
		switch {
		case directory == v.Root || slices.ContainsFunc(v.Modules, func(module Module) bool { return module.Directory == directory }):
		case slices.ContainsFunc(v.ExcludedRoots, func(root string) bool { return watch.Within(root, directory) }):
		case v.WorkspaceFile != "" && watch.Within(filepath.Dir(v.WorkspaceFile), directory):
			unused = append(unused, directory)
		default:
			others = append(others, directory)
		}
	}
	if v.Served != nil && len(others) != 0 {
		served := v.Served(ctx, others)
		foreign = slices.DeleteFunc(slices.Clone(others), func(directory string) bool { return slices.Contains(served, directory) })
		others = served
	}
	all := slices.Concat(others, unused, foreign)
	if len(all) == 0 {
		return ""
	}
	found := v.lookElsewhere(ctx, all, wanted)
	found.complete = found.complete && listed
	if wanted.similar {
		without := func(directory string) bool { return len(found.notes[directory]) == 0 }
		others, unused, foreign = slices.DeleteFunc(others, without), slices.DeleteFunc(unused, without), slices.DeleteFunc(foreign, without)
		wanted = missing{}
	}
	return found.list("The project does not include these modules of the checkout. Set dir to ask about one of them:", others) +
		found.list("The go.work file does not use these modules of the checkout, so no answer covers them:", unused) +
		found.list("The checkout has other modules that goplsd does not know. Start a session there or run `goplsd project add --root DIRECTORY` to ask about them:", foreign) +
		found.rest(wanted)
}

// hint tells what is wrong with the arguments of a call that failed or found
// nothing. The errors of the engine do not name the reason.
func (l *LeftOut) hint(ctx context.Context, read Read, tool string, params callArguments, outcome Outcome) (string, error) {
	switch tool {
	case "go_package_api":
		return l.packageHint(params.PackagePaths, outcome.Texts), nil
	case "go_file_context", "go_diagnostics", "go_symbol_references", "go_rename_symbol":
		if !outcome.Failed {
			return "", nil
		}
		var text strings.Builder
		for _, file := range append(slices.Clone(params.Files), params.File) {
			text.WriteString(l.fileHint(file))
		}
		if text.Len() != 0 || params.Symbol == "" {
			return text.String(), nil
		}
		return l.symbolHint(ctx, read, params.File, params.Symbol)
	}
	return "", nil
}

func (l *LeftOut) fileHint(file string) string {
	if _, known := l.files[file]; known || file == "" {
		return ""
	}
	info, err := os.Stat(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		text := fmt.Sprintf("`%s` does not exist.\n", file)
		var same []string
		for known := range l.files {
			if filepath.Base(known) == filepath.Base(file) {
				same = append(same, known)
			}
		}
		return text + list("Files of the project with this name:", same)
	case err != nil:
		return ""
	case info.IsDir():
		text := fmt.Sprintf("`%s` is a directory, and this tool needs a Go file.\n", file)
		if importPath, ok := l.view.importPath(file); ok && l.isPackage(file) {
			text += fmt.Sprintf("go_package_api describes the package %q.\n", importPath)
		}
		return text
	case filepath.Ext(file) != ".go":
		return notGoFile(file)
	}
	return noPackageFile(file)
}

func notGoFile(file string) string {
	return fmt.Sprintf("`%s` is not a Go file.\n", file)
}

func noPackageFile(file string) string {
	return fmt.Sprintf("`%s` belongs to no package of this project. Go ignores directories named testdata and names that begin with a dot or an underscore, and a directory with a go.mod file is another module.\n", file)
}

func (l *LeftOut) isPackage(directory string) bool {
	for file := range l.files {
		if filepath.Dir(file) == directory {
			return true
		}
	}
	return false
}

// packageHint names the requested packages without an answer. The engine leaves
// them out silently.
func (l *LeftOut) packageHint(importPaths, answers []string) string {
	var text strings.Builder
	answered := func(importPath string) bool {
		start := strconv.Quote(importPath) + " (package "
		return slices.ContainsFunc(answers, func(answer string) bool { return strings.HasPrefix(answer, start) })
	}
	for _, importPath := range importPaths {
		if answered(importPath) {
			continue
		}
		if directory, ok := l.view.packageDirectory(importPath); ok && l.isPackage(directory) {
			continue // The engine knows no file of it, so the build leaves out all of them.
		}
		directory := l.view.argument(importPath)
		if right, ok := l.view.importPath(directory); ok && l.isPackage(directory) {
			if answered(right) {
				continue
			}
			fmt.Fprintf(&text, "%q is not an import path. The package in this directory is %q.\n", importPath, right)
			continue
		}
		if !l.complete {
			continue
		}
		fmt.Fprintf(&text, noPackage+" %q.\n", importPath)
		similar := make(map[string]bool)
		for file := range l.files {
			if known, ok := l.view.importPath(filepath.Dir(file)); ok && path.Base(known) == path.Base(importPath) {
				similar[strconv.Quote(known)] = true
			}
		}
		text.WriteString(list("Packages of the project with a similar path:", slices.Collect(maps.Keys(similar))))
	}
	return text.String()
}

// symbolHint lists the symbols of a package that a wrong name can mean.
func (l *LeftOut) symbolHint(ctx context.Context, read Read, file, name string) (string, error) {
	directory := filepath.Dir(file)
	importPath, ok := l.view.importPath(directory)
	if !ok || l.files[file].out != nil {
		return "", nil
	}
	var files []string
	build := ""
	for candidate, found := range l.files {
		switch {
		case filepath.Dir(candidate) != directory:
		case found.out == nil:
			files = append(files, candidate)
		default:
			build = "In the build for " + l.platform() + ", "
		}
	}
	var mu sync.Mutex
	packages, imports := make(map[string]bool), make(map[string]bool)
	declared := make(map[string]string)
	parsed := 0
	if err := read(ctx, files, func(candidate string, content []byte) {
		set := token.NewFileSet()
		syntax := parseSyntax(set, candidate, content, 0)
		if syntax == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		parsed++
		packages[syntax.Name.Name] = true
		if candidate == file {
			for _, spec := range syntax.Imports {
				imported := path.Base(strings.Trim(spec.Path.Value, "\"`"))
				if spec.Name != nil {
					imported = spec.Name.Name
				}
				imports[imported] = true
			}
		}
		for _, symbol := range symbols(syntax) {
			declared[symbol.name] = fmt.Sprintf("%s (%s) %s", symbol.name, symbol.kind, l.view.position(candidate, set.PositionFor(symbol.at, false).Line))
		}
	}); err != nil {
		return "", err
	}
	if declared[name] != "" {
		return "", nil // The name is right, so the call failed for another reason.
	}
	own, qualified := strings.CutPrefix(name, importPath+".")
	if qualifier, member, found := strings.Cut(name, "."); !qualified && found && !strings.Contains(name, "/") {
		if imports[qualifier] {
			return "", nil
		}
		if packages[qualifier] {
			own, qualified = member, true
		}
	}
	switch {
	case qualified && declared[own] != "":
		return fmt.Sprintf("In its own package, the name of this symbol is %q.\n", own), nil
	case !qualified && strings.Contains(name, "/"):
		return "Name a symbol of another package as this file does, for example \"json.Decoder\", or give a file of the package that declares it.\n", nil
	}
	member := own[strings.LastIndexByte(own, '.')+1:]
	var similar []string
	for candidate, description := range declared {
		if strings.EqualFold(candidate[strings.LastIndexByte(candidate, '.')+1:], member) {
			similar = append(similar, description)
		}
	}
	if !l.complete || parsed != len(files) {
		return "", nil // A file without an answer can declare it.
	}
	subject := "The package"
	if build != "" {
		subject = build + "the package"
	}
	return fmt.Sprintf("%s %q declares no symbol %q.\n", subject, importPath, own) +
		cmp.Or(list("It declares these symbols with a similar name. "+l.view.relativePaths(), similar), "go_search finds the symbols of all packages.\n"), nil
}

func list(title string, entries []string) string {
	if len(entries) == 0 {
		return ""
	}
	slices.Sort(entries)
	var text strings.Builder
	text.WriteString(title + "\n")
	for _, entry := range entries[:min(len(entries), maxHints)] {
		text.WriteString("\t" + entry + "\n")
	}
	if len(entries) > maxHints {
		fmt.Fprintf(&text, "\t... and %d more\n", len(entries)-maxHints)
	}
	return text.String()
}
