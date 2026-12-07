package semanticindex

import (
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

const apiSource = `package api

// T is exported.
type T struct {
	N  int ` + "`json:\"n\"`" + `
	in hidden
	*E
}

type E struct{}

type hidden struct{ v int }

func (hidden) M() int { return 0 }

func (t *T) Get() int { return t.N }

func (T) unexported() {}

type I interface{ Get() int }

type G[P ~int | ~string] struct{ V P }

type A = G[int]

const K = 1.0 / 3

var V = func() any { type local struct{ next *local }; return local{} }()

func F(a, b int, rest ...string) (n int) { return a + b }

func helper(x int) int { return x }
`

func apiDigest(t *testing.T, source string) [sha256.Size]byte {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "api.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := new(types.Config).Check("example.test/api", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.New()
	if err := writeAPI(sum, pkg); err != nil {
		t.Fatal(err)
	}
	return [sha256.Size]byte(sum.Sum(nil))
}

func TestAPIDigestFollowsWhatImportersSee(t *testing.T) {
	base := apiDigest(t, apiSource)
	for _, test := range []struct {
		name, old, new string
		changes        bool
	}{
		{"function body", "return a + b", "return a - b", false},
		{"declarations moved", "// T is exported.\n", "// T is exported.\n//\n// It moves down.\n", false},
		{"unexported function", "func helper(x int) int { return x }", "func helper(x, y int) int { return x + y }", false},
		{"field tag", `json:"n"`, `json:"m"`, true},
		{"method of an unexported field type", "func (hidden) M() int { return 0 }", "func (hidden) M() int { return 0 }\n\nfunc (hidden) z() {}", true},
		{"field of an unexported field type", "struct{ v int }", "struct{ v int64 }", true},
		{"unexported method", "func (T) unexported() {}", "func (T) unexported() {}\n\nfunc (T) other() {}", true},
		{"pointer receiver", "func (T) unexported() {}", "func (*T) unexported() {}", true},
		{"constant value", "1.0 / 3", "2.0 / 3", true},
		// Both values round to the same 512 bits, as in export data, but an
		// importer computing 1/(K-1.0/3) accepts only one of them.
		{"constant value below 512 bits", "1.0 / 3", "1.0/3 + 0x1p-600", true},
		{"constraint", "~int | ~string", "~int", true},
		{"alias target", "type A = G[int]", "type A = G[string]", true},
		{"interface method", "interface{ Get() int }", "interface{ Get() int; Put() }", true},
		{"embedded field", "\t*E\n", "\te *E\n", true},
		{"variadic parameter", "rest ...string", "rest []string", true},
		{"parameter name", "F(a, b int, rest ...string) (n int) { return a + b }", "F(x, b int, rest ...string) (n int) { return x + b }", true},
		{"result name", "(n int)", "(m int)", true},
		{"package name", "package api", "package other", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if strings.Count(apiSource, test.old) != 1 {
				t.Fatalf("%q does not occur once", test.old)
			}
			got := apiDigest(t, strings.Replace(apiSource, test.old, test.new, 1))
			if changed := got != base; changed != test.changes {
				t.Fatalf("digest changed %v, want %v", changed, test.changes)
			}
		})
	}
}
