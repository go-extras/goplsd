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
	return Answer{Declared: declaredIn(files, importPath, params.Symbols)}, nil
}

// declaring is a file with those of the names that it declares. It does not keep
// the content, because a package can be large.
type declaring struct {
	path     string
	pkg      string
	selected bool
	names    map[string]bool
}

func (f *sourceFile) declares(importPath string, names []string) map[string]bool {
	declared := make(map[string]bool)
	for _, symbol := range symbols(f.syntax) {
		for _, name := range names {
			if fitName(plainName(name), f.syntax.Name.Name, importPath, symbol.name) != fitNone {
				declared[name] = true
			}
		}
	}
	return declared
}

// declaredIn chooses a file of the package and says how it calls the names. A
// directory can have two packages, one of them for tests.
func declaredIn(files []declaring, importPath string, names []string) []Declared {
	packages := make(map[string]map[string]bool) // the names that each one declares
	for _, file := range files {
		if packages[file.pkg] == nil {
			packages[file.pkg] = make(map[string]bool)
		}
		for name := range file.names {
			packages[file.pkg][name] = true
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
		if _, position := ParsePosition(name); position || packages[own][name] || importPath == "" || strings.Contains(name, "/") {
			continue
		}
		// Without the import path, the name could mean a declaration of another
		// directory.
		suffix := ""
		for pkg, has := range packages {
			if has[name] && strings.HasSuffix(pkg, "_test") {
				suffix = "_test"
			}
		}
		declared[i].Name = importPath + suffix + "." + strings.TrimPrefix(plainName(name), own+".")
	}
	return declared
}

func buildOrder(selected bool) int {
	if selected {
		return 0
	}
	return 1
}
