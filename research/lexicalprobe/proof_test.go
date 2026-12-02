package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestSyntaxComparedWithTypes(t *testing.T) {
	cases := []struct {
		name, source string
		occurrences  int
	}{
		{"ordinary", "func f(){ n := 1; n = n+1; _ = n }", 4},
		{"multiple", "func f(){ n, other := 1, 2; _ = other; _ = n }", 2},
		{"closure", "func f(){ n := 1; use := func(){ _ = n }; use() }", 2},
		{"nested block", "func f(){ if true { n := 0; _ = n } }", 2},
		{"separate functions", "func f(){ n := 1; _ = n }; func other(n int){}", 2},
		{"map key", "type T map[int]int; func f(){ n := 1; _ = n; _ = T{n: 2} }", 0},
		{"struct key", "type T struct{n int}; func f(){ n := 1; _ = n; _ = T{n: 2} }", 0},
		{"literal value", "type T map[int]int; func f(){ n := 1; _ = T{2:n} }", 2},
		{"shadow", "func f(){ n := 1; _ = n; { n := 2; _ = n } }", 0},
		{"parameter redeclared", "func f(n int){ n, other := 1, 2; _ = n; _ = other }", 0},
		{"redeclared short", "func f(){ n := 0; n, other := 1, 2; _ = n; _ = other }", 0},
		{"outer in RHS", "var n = 2; func f(){ n := n; _ = n }", 0},
		{"closure shadows", "func f(){ n := 1; _ = func(n int)int{return n}; _ = n }", 0},
		{"selector", "type T struct{n int}; func f(){ n := 1; _ = n; _ = T{}.n }", 0},
		{"range", "func f(){ for _, n := range []int{1} { _ = n } }", 0},
		{"type switch", "func f(a any){ switch n := a.(type) {case int: _ = n} }", 0},
		{"label", "func f(){ n := 0; n: n++; if n<2 { goto n } }", 0},
		{"source mapping", "//line generated.go:100\nfunc f(){ n := 1; _ = n }", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := token.NewFileSet()
			f, err := parser.ParseFile(fs, "case.go", "package p\n"+tc.source, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			info := &types.Info{Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object)}
			var conf types.Config
			if _, err := conf.Check("example.org/p", fs, []*ast.File{f}, info); err != nil {
				t.Fatal(err)
			}
			var got int
			for _, g := range groups(f) {
				if g.def.Name == "n" {
					got += 1 + len(g.uses)
				}
			}
			if got != tc.occurrences {
				t.Fatalf("got %d occurrences, want %d", got, tc.occurrences)
			}
			var c census
			compare(&packages.Package{Syntax: []*ast.File{f}, TypesInfo: info}, &c)
			if c.Mismatches != 0 {
				t.Fatalf("incorrect certified group: %+v", c)
			}
		})
	}
}

func TestQueryUsesSavedUTF16Positions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unicode.go")
	for _, tc := range []struct {
		extra string
		want  [][4]int
	}{
		{"", [][4]int{{1, 21, 1, 22}, {1, 33, 1, 34}}},
		{"; π++", [][4]int{{1, 21, 1, 22}, {1, 33, 1, 34}, {1, 36, 1, 37}}},
	} {
		src := fmt.Sprintf("package p\r\nfunc f() { _ = \"🌱\"; π := 1; _ = π%s }\r\n", tc.extra)
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		res, err := queryPoint(pointQuery{File: path, Offset: strings.Index(src, "π :=") + 1})
		if err != nil {
			t.Fatal(err)
		}
		if res.Definition == nil || *res.Definition != tc.want[0] || !slices.Equal(res.References, tc.want) {
			t.Fatalf("got %v, want %v", res.References, tc.want)
		}
	}
}

func TestDirectorySelectionNeedsWorkspaceMembership(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/parent\n\ngo 1.26\n")
	write("p.go", "package parent\n")
	write("sub/q.go", "package sub\nfunc f(){ n:=1; _=n }\n")
	write("sub/excluded.go", "//go:build lexicalprobe_extra_test_tag\n\npackage sub\n")
	for _, nested := range []bool{false, true} {
		if nested {
			write("sub/go.mod", "module example.test/child\n\ngo 1.26\n")
		}
		names, err := selectedNames(sub)
		if err != nil || !slices.Equal(names, []string{"q.go"}) {
			t.Fatalf("directory membership %v: %v", names, err)
		}
		cmd := exec.CommandContext(t.Context(), "go", "list", "-f", "{{.Dir}}", "./...")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "GOWORK=off", "GOENV=off", "GO111MODULE=on", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local")
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list: %v: %s", err, data)
		}
		lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n")), "\n")
		if slices.Contains(lines, sub) == nested {
			t.Fatalf("workspace membership disagrees with nested module state: %v", lines)
		}
	}
}
