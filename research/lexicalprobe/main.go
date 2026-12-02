package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf16"

	"golang.org/x/tools/go/packages"
)

type census struct {
	DirectoryComparisons, DirectoryMismatches, DirectoryErrors int
	Packages, SelectedFiles, ShortVariables, ShortOccurrences  int
	EligibleVariables, EligibleOccurrences, Mismatches         int
}

// Directory discovery is conditional on an independently verified workspace and
// active package. This experiment targets the ordinary cgo-disabled profile.
func selectedNames(dir string) ([]string, error) {
	pkg, err := build.Default.ImportDir(dir, 0)
	if err != nil {
		return nil, err
	}
	return pkg.GoFiles, nil
}

func compareDirectory(pkg *packages.Package, counts *census) {
	if len(pkg.GoFiles) == 0 {
		return
	}
	names, err := selectedNames(filepath.Dir(pkg.GoFiles[0]))
	if err != nil {
		counts.DirectoryErrors++
		return
	}
	expected := make([]string, 0, len(pkg.GoFiles))
	for _, path := range pkg.GoFiles {
		expected = append(expected, filepath.Base(path))
	}
	slices.Sort(expected)
	slices.Sort(names)
	counts.DirectoryComparisons++
	if !slices.Equal(names, expected) {
		counts.DirectoryMismatches++
	}
}

func compare(pkg *packages.Package, counts *census) {
	refs := make(map[types.Object]int)
	for _, obj := range pkg.TypesInfo.Uses {
		refs[obj]++
	}
	counts.Packages++
	compareDirectory(pkg, counts)
	for _, f := range pkg.Syntax {
		counts.SelectedFiles++
		for n := range ast.Preorder(f) {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if stmt.Tok == token.DEFINE {
					for _, expr := range stmt.Lhs {
						countShort(pkg.TypesInfo, refs, counts, expr)
					}
				}
			case *ast.RangeStmt:
				if stmt.Tok == token.DEFINE {
					countShort(pkg.TypesInfo, refs, counts, stmt.Key)
					countShort(pkg.TypesInfo, refs, counts, stmt.Value)
				}
			}
		}
		for _, g := range groups(f) {
			obj, ok := pkg.TypesInfo.Defs[g.def].(*types.Var)
			counts.EligibleVariables++
			counts.EligibleOccurrences += 1 + len(g.uses)
			if !ok || refs[obj] != len(g.uses) || slices.ContainsFunc(g.uses, func(id *ast.Ident) bool {
				return pkg.TypesInfo.Uses[id] != obj
			}) {
				counts.Mismatches++
			}
		}
	}
}

func countShort(info *types.Info, refs map[types.Object]int, counts *census, expr ast.Expr) {
	id, ok := expr.(*ast.Ident)
	if !ok || id.Name == "_" {
		return
	}
	if obj, ok := info.Defs[id].(*types.Var); ok {
		counts.ShortVariables++
		counts.ShortOccurrences += 1 + refs[obj]
	}
}

type pointQuery struct {
	File   string
	Offset int
}

type directoryResult struct {
	Selected    bool
	Nanoseconds int64
}

func checkDirectories(ctx context.Context, queries []pointQuery) error {
	out := make([]directoryResult, 0, len(queries))
	for _, q := range queries {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		names, err := selectedNames(filepath.Dir(q.File))
		if err != nil {
			return err
		}
		out = append(out, directoryResult{Selected: slices.Contains(names, filepath.Base(q.File)), Nanoseconds: time.Since(start).Nanoseconds()})
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

type pointResult struct {
	Definition  *[4]int
	References  [][4]int
	Nanoseconds int64
}

func queryPoint(q pointQuery) (pointResult, error) {
	start := time.Now()
	src, err := os.ReadFile(q.File)
	if err != nil {
		return pointResult{}, err
	}
	files := token.NewFileSet()
	f, err := parser.ParseFile(files, "input.go", src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return pointResult{}, err
	}
	file := files.File(f.Pos())
	if q.Offset < 0 || q.Offset >= len(src) {
		return pointResult{}, errors.New("offset outside input")
	}
	at := file.Pos(q.Offset)
	var result pointResult
	for _, g := range groups(f) {
		contains := func(id *ast.Ident) bool { return at >= id.Pos() && at < id.End() }
		if !contains(g.def) && !slices.ContainsFunc(g.uses, contains) {
			continue
		}
		r := span(file, src, g.def)
		result.Definition = &r
		result.References = append(result.References, r)
		for _, use := range g.uses {
			result.References = append(result.References, span(file, src, use))
		}
		break
	}
	result.Nanoseconds = time.Since(start).Nanoseconds()
	return result, nil
}

func span(file *token.File, src []byte, id *ast.Ident) [4]int {
	start := file.Offset(id.Pos())
	line := bytes.LastIndexByte(src[:start], '\n') + 1
	col := 0
	for _, r := range string(src[line:start]) {
		col += utf16.RuneLen(r)
	}
	end := col
	for _, r := range id.Name {
		end += utf16.RuneLen(r)
	}
	return [4]int{file.Line(id.Pos()) - 1, col, file.Line(id.End()) - 1, end}
}

func run(ctx context.Context) error {
	points := flag.Bool("points", false, "read a JSON array of {File, Offset} queries from stdin")
	directories := flag.Bool("directories", false, "check file membership within known package directories")
	flag.Parse()
	encoder := json.NewEncoder(os.Stdout)
	if *points || *directories {
		var queries []pointQuery
		if err := json.NewDecoder(os.Stdin).Decode(&queries); err != nil {
			return err
		}
		if *directories {
			return checkDirectories(ctx, queries)
		}
		out := make([]pointResult, 0, len(queries))
		for _, q := range queries {
			if err := ctx.Err(); err != nil {
				return err
			}
			item, err := queryPoint(q)
			if err != nil {
				return err
			}
			out = append(out, item)
		}
		return encoder.Encode(out)
	}
	if flag.NArg() != 1 {
		return errors.New("supply the directory of a module to survey, or use -points")
	}
	pkgs, err := packages.Load(&packages.Config{Dir: flag.Arg(0), Mode: packages.LoadSyntax, Context: ctx}, "./...")
	if err != nil {
		return err
	}
	if len(pkgs) == 0 || packages.PrintErrors(pkgs) != 0 {
		return errors.New("census requires a complete package load")
	}
	var counts census
	for _, pkg := range pkgs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pkg.IllTyped {
			return errors.New("census encountered an ill-typed package")
		}
		compare(pkg, &counts)
	}
	if err := encoder.Encode(counts); err != nil {
		return err
	}
	if counts.Mismatches != 0 {
		return errors.New("syntax and type information disagree")
	}
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
