// Command cgo-study examines Go navigation over the compiler's cgo inputs.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/packages"
)

type location struct {
	File  string `json:"file"`
	Line  int    `json:"line"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type query struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

type answer struct {
	Definition *location  `json:"definition,omitempty"`
	References []location `json:"references,omitempty"`
	Refused    bool       `json:"refused,omitempty"`
}

type facts struct {
	definitions map[types.Object]location
	references  map[types.Object][]location
	occurrences map[location]types.Object
}

func sourcePosition(fset *token.FileSet, sources map[string][][]byte, id *ast.Ident) (location, bool) {
	start, end := fset.PositionFor(id.Pos(), false), fset.PositionFor(id.End(), false)
	if _, original := sources[start.Filename]; !original {
		start, end = fset.PositionFor(id.Pos(), true), fset.PositionFor(id.End(), true)
	}
	lines := sources[start.Filename]
	if start.Filename != end.Filename || start.Line != end.Line || start.Line < 1 || start.Line > len(lines) {
		return location{}, false
	}
	line := lines[start.Line-1]
	first, last := start.Column-1, end.Column-1
	if first < 0 || last < first || last > len(line) || !bytes.Equal(line[first:last], []byte(id.Name)) {
		return location{}, false
	}
	return location{start.Filename, start.Line - 1, first, last}, true
}

func originalSources(root string, pkgs []*packages.Package) (_ map[string][][]byte, resultErr error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	sources := map[string][][]byte{}
	for _, pkg := range pkgs {
		for _, path := range pkg.GoFiles {
			relative, err := filepath.Rel(root, path)
			if err != nil || !filepath.IsLocal(relative) {
				continue
			}
			data, err := dir.ReadFile(relative)
			if err != nil {
				return nil, err
			}
			sources[path] = bytes.Split(data, []byte("\n"))
		}
	}
	return sources, nil
}

func run(root string, queries []query) error {
	pkgs, err := packages.Load(&packages.Config{Dir: root, Mode: packages.LoadSyntax}, "./...")
	if err != nil {
		return err
	}
	if packages.PrintErrors(pkgs) != 0 {
		return errors.New("type loading failed")
	}
	sources, err := originalSources(root, pkgs)
	if err != nil {
		return err
	}
	index := facts{map[types.Object]location{}, map[types.Object][]location{}, map[location]types.Object{}}
	var shapeLengths []int64
	for _, pkg := range pkgs {
		// Shape exposes a header-dependent type to the external test driver.
		if object := pkg.Types.Scope().Lookup("Shape"); object != nil {
			if shape, ok := object.Type().(*types.Array); ok {
				shapeLengths = append(shapeLengths, shape.Len())
			}
		}
		for _, bindings := range []map[*ast.Ident]types.Object{pkg.TypesInfo.Defs, pkg.TypesInfo.Uses} {
			for id, object := range bindings {
				if object == nil {
					continue
				}
				pos, ok := sourcePosition(pkg.Fset, sources, id)
				if !ok {
					continue
				}
				pos.File, err = filepath.Rel(root, pos.File)
				if err != nil {
					return err
				}
				pos.File = filepath.ToSlash(pos.File)
				index.occurrences[pos] = object
				index.references[object] = append(index.references[object], pos)
				if pkg.TypesInfo.Defs[id] != nil {
					index.definitions[object] = pos
				}
			}
		}
	}
	answers := make(map[string]answer, len(queries))
	for _, probe := range queries {
		result := answer{Refused: true}
		for pos, object := range index.occurrences {
			if pos.File != probe.File || pos.Line != probe.Line || probe.Column < pos.Start || probe.Column >= pos.End {
				continue
			}
			if def, ok := index.definitions[object]; ok {
				refs := index.references[object]
				slices.SortFunc(refs, func(a, b location) int {
					return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line),
						cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
				})
				result = answer{Definition: &def, References: slices.Compact(refs)}
			}
			break
		}
		answers[probe.Name] = result
	}
	slices.Sort(shapeLengths)
	return json.NewEncoder(os.Stdout).Encode(struct {
		Shapes  []int64           `json:"shapes"`
		Answers map[string]answer `json:"answers"`
	}{shapeLengths, answers})
}

func main() {
	if len(os.Args) != 2 || !filepath.IsAbs(os.Args[1]) {
		fmt.Fprintln(os.Stderr, "usage: cgo-study /absolute/fixture")
		os.Exit(2)
	}
	var queries []query
	err := json.NewDecoder(os.Stdin).Decode(&queries)
	if err == nil {
		err = run(os.Args[1], queries)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
