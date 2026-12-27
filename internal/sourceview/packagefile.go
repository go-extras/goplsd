package sourceview

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/watch"
)

// PackageFile is no tool of an agent. A call of a Go tool can name the
// directory of a package together with symbols, but the engine takes only a
// file there. This question has such a directory as file, and the names as
// symbols. Declared in its answer has the names in the order of the call, each
// with the same file. In it, they mean the declarations of the package.
// Without names, Declared has the files of the directory that the build selects.
const PackageFile = "package_file"

// fileOfPackage answers this question. It needs no types.
func (v *View) fileOfPackage(ctx context.Context, arguments json.RawMessage) (Answer, error) {
	var params callArguments
	if err := json.Unmarshal(arguments, &params); err != nil || params.File == "" {
		return Answer{}, ErrNoAnswer
	}
	directory := v.path(params.File)
	switch info, err := os.Stat(directory); {
	case errors.Is(err, fs.ErrNotExist):
		return Answer{Text: fmt.Sprintf("`%s` does not exist.\n", directory), Failed: true}, nil
	case err != nil:
		return Answer{Text: fmt.Sprintf("goplsd cannot read `%s`.\n", directory), Failed: true}, nil
	case !info.IsDir():
		return Answer{Text: notGoFile(directory), Failed: true}, nil
	}
	tree, err := watch.ListPackageFiles(ctx, v.options(), directory)
	if err != nil {
		return Answer{}, err
	}
	found := &sources{GoTree: tree}
	var mu sync.Mutex
	var files []declaring
	importPath, _ := v.importPath(directory)
	if _, vendored, ok := strings.Cut(importPath, "/vendor/"); ok {
		importPath = vendored
	}
	err = found.each(ctx, func(file watch.GoFile, content []byte) {
		parsed := parse(file.Path, content)
		if parsed == nil {
			return
		}
		next := declaring{path: file.Path, pkg: parsed.syntax.Name.Name, selected: v.selected(file.Path, content), names: parsed.declares(importPath, params.Symbols)}
		mu.Lock()
		files = append(files, next)
		mu.Unlock()
	})
	if err := errors.Join(err, found.Close()); err != nil {
		return Answer{}, err
	}
	if len(files) == 0 {
		answer, err := v.noOutline(ctx, directory, true, len(found.Files) != 0)
		answer.Failed = true
		return answer, err
	}
	if len(params.Symbols) == 0 {
		return Answer{Declared: selectedFiles(files)}, nil
	}
	return Answer{Declared: declaredIn(files, importPath, params.Symbols)}, nil
}

func selectedFiles(files []declaring) []Declared {
	var selected []Declared
	for _, file := range files {
		if file.selected {
			selected = append(selected, Declared{File: file.path})
		}
	}
	slices.SortFunc(selected, func(a, b Declared) int { return cmp.Compare(a.File, b.File) })
	return selected
}

// declaring is a file with those of the names that it declares. It does not keep
// the content, because a package can be large.
type declaring struct {
	path     string
	pkg      string
	selected bool
	names    namesIn
}

// namesIn has for each name what it means in a package: "" if this is the name of
// a declaration, and T.Method for Method alone.
type namesIn map[string][]string

func (f *sourceFile) declares(importPath string, names []string) namesIn {
	declared := make(namesIn)
	for _, symbol := range symbols(f.syntax) {
		for _, name := range names {
			switch fitName(plainName(name), f.syntax.Name.Name, importPath, symbol.name) {
			case fitNone:
			case fitMember:
				declared[name] = append(declared[name], symbol.name)
			default:
				declared[name] = append(declared[name], "")
			}
		}
	}
	return declared
}

// one returns the only meaning of a name. Files for different systems can
// declare the same method.
func (n namesIn) one(name string) (string, bool) {
	all := n[name]
	if len(all) == 0 {
		return "", false
	}
	if slices.Contains(all, "") {
		return "", true
	}
	return all[0], !slices.ContainsFunc(all, func(other string) bool { return other != all[0] })
}

// declaredIn chooses a file of the package and says how it calls the names. A
// directory can have two packages, one of them for tests.
func declaredIn(files []declaring, importPath string, names []string) []Declared {
	packages := make(map[string]namesIn)
	for _, file := range files {
		if packages[file.pkg] == nil {
			packages[file.pkg] = make(namesIn)
		}
		for name, meanings := range file.names {
			packages[file.pkg][name] = append(packages[file.pkg][name], meanings...)
		}
	}
	count := func(file declaring) int { return len(packages[file.pkg]) }
	chosen := slices.MinFunc(files, func(a, b declaring) int {
		return cmp.Or(cmp.Compare(count(b), count(a)), cmp.Compare(len(b.names), len(a.names)), cmp.Compare(testOrder(a.path), testOrder(b.path)),
			cmp.Compare(buildOrder(a.selected), buildOrder(b.selected)), cmp.Compare(a.path, b.path))
	})
	own := chosen.pkg
	declared := make([]Declared, len(names))
	for i, name := range names {
		declared[i] = Declared{File: chosen.path, Name: name}
		if _, position := ParsePosition(name); position || strings.Contains(name, "/") {
			continue
		}
		pkg := own
		for other, has := range packages {
			if len(packages[own][name]) == 0 && len(has[name]) != 0 {
				pkg = other
			}
		}
		// The engine would first find a function M of another directory for the
		// method T.M, so it needs the type.
		member, known := packages[pkg].one(name)
		if known && pkg == own {
			declared[i].Name = cmp.Or(member, name)
			continue
		}
		if importPath == "" {
			continue
		}
		// With the import path, the name cannot mean a declaration of another
		// directory. If several types have such a method, the engine lists them.
		suffix := ""
		if strings.HasSuffix(pkg, "_test") {
			suffix = "_test"
		}
		if !known || member == "" {
			member = strings.TrimPrefix(plainName(name), pkg+".")
		}
		declared[i].Name = importPath + suffix + "." + member
	}
	return declared
}

func buildOrder(selected bool) int {
	if selected {
		return 0
	}
	return 1
}
