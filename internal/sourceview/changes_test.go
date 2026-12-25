package sourceview_test

import (
	"fmt"
	"go/token"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func TestCompare(t *testing.T) {
	t.Parallel()
	type files map[string]string
	for _, test := range []struct {
		name          string
		before, after files
		want          []string
	}{
		{"function", files{"a/a.go": "package a\n\nfunc F() int { return 1 }\n\nfunc Same() {}\n"},
			files{"a/a.go": "package a\n\n// F is one.\nfunc F() int { return 2 }\n\nfunc Same() {}\n\nfunc (t *T[K]) New(x int) {}\n"},
			[]string{"a a", "changed a/a.go:3-4 F: func F() int", "added a/a.go:8-8 T.New: func (t *T[K]) New(x int)"}},
		{"signature", files{"a.go": "package a\n\nfunc F(a int) {}\n"}, files{"a.go": "package a\n\nfunc F(\n\ta string,\n) {}\n"},
			[]string{". a", "changed a.go:3-5 F: func F(a string) before func F(a int)"}},
		{"comments and spaces", files{"a.go": "package a\n\n// F is one.\nfunc F() { a(1) }\n\ntype T int // one\n"},
			files{"a.go": "package a\n\n// F is two.\nfunc F() {\n\ta(\n\t\t1,\n\t)  // now\n}\n\ntype T int // two\n"},
			[]string{". a", "commented a.go:3-8 F: func F()", "commented a.go:10-10 T: type T int"}},
		{"semicolons", files{"a.go": "package a\n\nfunc F() int {\n\tswitch f(); {\n\tcase true:\n\t\treturn 1\n\t}\n}\n\nfunc G() { a(); b() }\n"},
			files{"a.go": "package a\n\nfunc F() int {\n\tswitch ; f() {\n\tcase true:\n\t\treturn 1\n\t}\n}\n\nfunc G() {\n\ta()\n\tb()\n}\n"},
			[]string{". a", "changed a.go:3-8 F: func F() int", "commented a.go:10-13 G: func G()"}},
		{"directives", files{"a.go": "package a\n\n//go:embed a.txt\nvar s string\n\n// F is one.\n//\n//go:noinline\nfunc F() {}\n"},
			files{"a.go": "package a\n\n//go:embed b.txt\nvar s string\n\n// F is one.\nfunc F() {}\n"},
			[]string{". a", "changed a.go:3-4 s: var s string", "changed a.go:6-7 F: func F()"}},
		{"line ends", files{"a.go": "package a\n\n// F is one.\nfunc F() {\n}\n"}, files{"a.go": "package a\r\n\r\n// F is one.\r\nfunc F() {\r\n}\r\n"},
			[]string{". a", "rest a.go"}},
		{"moved in the package", files{"a.go": "package a\n\nfunc F() {}\n\nfunc G() {}\n"}, files{"a.go": "package a\n\nfunc G() {}\n", "b.go": "package a\n\nfunc F() {}\n"},
			[]string{". a", "rest a.go", "rest b.go"}},
		{"moved to another package", files{"a/a.go": "package a\n\nfunc F() {}\n"}, files{"b/b.go": "package b\n\nfunc F() {}\n"},
			[]string{"a a", "removed a/a.go:3-3 F: func F()", "b b", "added b/b.go:3-3 F: func F()"}},
		{"groups", files{"a.go": "package a\n\ntype (\n\tA struct{ x int }\n\tB int\n)\n\nconst (\n\tOne = 1\n\tTwo = 2\n\tThree = 3\n)\n"},
			files{"a.go": "package a\n\ntype (\n\tA struct{ x string }\n\tB int\n)\n\nconst (\n\tOne = 1\n\t// Two is more.\n\tTwo = 3\n)\n\nvar x, _, y = 1, 2, 3\n\nvar _ I = T{}\n"},
			[]string{". a", "changed a.go:4-4 A: type A struct", "changed a.go:10-11 Two: const Two = 3 before const Two = 2", "added a.go:14-14 x,y: var x, _, y = 1, 2, 3", "removed a.go:11-11 Three: const Three = 3"}},
		{"group to a single one", files{"a.go": "package a\n\ntype (\n\tA int\n)\n"}, files{"a.go": "package a\n\ntype A int\n"}, []string{". a", "rest a.go"}},
		{"constant to a variable", files{"a.go": "package a\n\nconst x = 1\n"}, files{"a.go": "package a\n\nvar x = 1\n"},
			[]string{". a", "changed a.go:3-3 x: var x = 1 before const x = 1"}},
		{"one for each system", files{"a_linux.go": "package a\n\nfunc F() { linux() }\n", "a_darwin.go": "package a\n\nfunc F() {}\n"},
			files{"a_linux.go": "package a\n\nfunc F() {}\n", "a_darwin.go": "package a\n\nfunc F() {}\n", "a_windows.go": "package a\n\nfunc F() { windows() }\n"},
			[]string{". a", "changed a_linux.go:3-3 F: func F()", "added a_windows.go:3-3 F: func F()", "rest a_darwin.go"}},
		{"several init", files{"a.go": "package a\n\nfunc init() { a() }\n\nfunc init() { b() }\n"}, files{"a.go": "package a\n\nfunc init() { b() }\n"},
			[]string{". a", "removed a.go:3-3 init: func init()", "rest a.go"}},
		{"tests of another package", files{"a_test.go": "package a_test\n\nfunc F() {}\n"}, files{"a.go": "package a\n\nfunc F() {}\n"},
			[]string{". a", "added a.go:3-3 F: func F()", ". a_test", "removed a_test.go:3-3 F: func F()"}},
		{"only imports", files{"a.go": "package a\n\nimport \"io\"\n"}, files{"a.go": "package a\n\nimport \"os\"\n"}, []string{". a", "rest a.go"}},
		{"removed file", files{"a.go": "package a\n\nvar x int\n"}, nil, []string{". a", "removed a.go:3-3 x: var x int"}},
		{"syntax error", files{"a.go": "package a\n\nfunc F() {}\n"}, files{"a.go": "package a\n\nfunc F() {}\n\nfunc {\n"}, []string{". a", "broken a.go"}},
		{"no package clause", nil, files{"a.go": "", "b.go": "package b\n\nfunc F() {}\n"}, []string{". ", "broken a.go", ". b", "added b.go:3-3 F: func F()"}},
		{"nothing", nil, nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			versions := func(all files) (list []sourceview.FileVersion) {
				for name, content := range all {
					list = append(list, sourceview.FileVersion{Path: name, Content: []byte(content)})
				}
				return list
			}
			var got []string
			for _, pkg := range sourceview.Compare(versions(test.before), versions(test.after)) {
				got = append(got, pkg.Directory+" "+pkg.Name)
				for _, change := range pkg.Changes {
					line := fmt.Sprintf("%s %s:%d-%d %s: %s", []string{"added", "changed", "commented", "removed"}[change.Kind], change.File, change.First, change.Last, strings.Join(change.Names, ","), change.Head)
					if change.Before != "" {
						line += " before " + change.Before
					}
					got = append(got, line)
				}
				for _, file := range pkg.Rest {
					got = append(got, "rest "+file)
				}
				for _, file := range pkg.Broken {
					got = append(got, "broken "+file)
				}
			}
			c.Assert(got, qt.DeepEquals, test.want)
		})
	}
}

func TestSourceOfChange(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	changes := sourceview.Compare(nil, []sourceview.FileVersion{{Path: "a.go", Content: []byte("package a\n\nconst (\n\t// One is one.\n\tOne = 1 // really\n)\n\n// F does it.\nfunc F() {\n\ta()\n}")}})
	c.Assert(changes, qt.HasLen, 1)
	c.Assert(changes[0].Changes, qt.HasLen, 2)
	c.Assert(changes[0].Changes[0].Source, qt.Equals, "\t// One is one.\n\tOne = 1 // really")
	c.Assert(changes[0].Changes[1].Source, qt.Equals, "// F does it.\nfunc F() {\n\ta()\n}")
	c.Assert(changes[0].Changes[0].Token, qt.Equals, token.CONST)
	c.Assert(changes[0].Changes[1].Token, qt.Equals, token.FUNC)
}
