package semanticindex

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"
)

// Native gopls looks for the uses of a corresponding method only in some
// packages: in those that depend on a package with a candidate or on the
// declaring package of the queried method, in the package that declares the
// corresponding method when it has a candidate, and in the declaring package
// of the queried method, where it compares each use by the type that declares
// the used method.
func TestMethodReferencesKeepTheNativeScope(t *testing.T) {
	checkReceiverCases(t, methodScopeCases)
}

// The graph keeps the packages that lead to a workspace package, also
// through a package outside the workspace, and follows variants by name.
func TestImportGraphDependents(t *testing.T) {
	graph := newImportGraph([]packageInput{
		{ImportPath: "fmt", DepOnly: true},
		{ImportPath: "example.test/m/a", Imports: []string{"fmt"}},
		{ImportPath: "example.test/outside", DepOnly: true, Imports: []string{"example.test/m/a", "fmt"}},
		{ImportPath: "example.test/unrelated", DepOnly: true, Imports: []string{"fmt"}},
		{ImportPath: "example.test/m/b", Imports: []string{"example.test/outside", "example.test/unrelated"}},
		{ImportPath: "example.test/m/c", Imports: []string{"example.test/m/b", "example.test/m/a"}},
		{ImportPath: "example.test/m/d"},
		{ImportPath: "example.test/m/a [example.test/m/a.test]", Imports: []string{"fmt"}},
		{ImportPath: "example.test/m/b [example.test/m/a.test]", DepOnly: true, Imports: []string{"example.test/m/a"},
			ImportMap: map[string]string{"example.test/m/a": "example.test/m/a [example.test/m/a.test]"}},
		{ImportPath: "example.test/m/a_test [example.test/m/a.test]", Imports: []string{"example.test/m/b"},
			ImportMap: map[string]string{"example.test/m/b": "example.test/m/b [example.test/m/a.test]"}},
	})
	if graph.node("fmt") >= 0 || graph.node("example.test/unrelated") >= 0 {
		t.Errorf("graph keeps a package that leads to no workspace package: %q", graph.names)
	}
	for _, test := range []struct {
		name        string
		roots, want []string
	}{
		{"through a package outside the workspace", []string{"example.test/m/a"},
			[]string{"example.test/m/b", "example.test/m/c", "example.test/outside"}},
		{"root that depends on another root", []string{"example.test/m/a", "example.test/m/b"},
			[]string{"example.test/m/b", "example.test/m/c", "example.test/outside"}},
		{"test variant", []string{"example.test/m/a [example.test/m/a.test]"},
			[]string{"example.test/m/a_test [example.test/m/a.test]", "example.test/m/b [example.test/m/a.test]"}},
		{"no importer", []string{"example.test/m/d"}, nil},
		{"unknown package", []string{"fmt"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			roots := make(map[string]struct{})
			for _, root := range test.roots {
				roots[root] = struct{}{}
			}
			got := slices.Sorted(maps.Keys(graph.dependents(roots)))
			if !slices.Equal(got, test.want) {
				t.Errorf("dependents = %q, want %q", got, test.want)
			}
		})
	}
}

// Checkouts with the same packages share one graph, and an edited import
// gives a checkout its own.
func TestSnapshotsShareAnEqualImportGraph(t *testing.T) {
	root, engine := declarationTestIndex(t)
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, other} {
		writeDeclarationFixture(t, dir, "go.mod", "module example.test/shared\n\ngo 1.26\n")
		writeDeclarationFixture(t, dir, "a/a.go", "package a\n")
		writeDeclarationFixture(t, dir, "b/b.go", "package b\n\nimport _ \"example.test/shared/a\"\n")
	}
	graph := func(checkout string) *importGraph {
		live := engine.checkouts[checkout]
		return live.versions[live.current].imports
	}
	first, err := engine.Attach(t.Context(), "first", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Attach(t.Context(), "second", other, nil); err != nil {
		t.Fatal(err)
	}
	shared := graph("first")
	if shared != graph("second") {
		t.Fatal("equal checkouts have separate import graphs")
	}
	writeDeclarationFixture(t, root, "b/b.go", "package b\n")
	if _, err := engine.Update(t.Context(), "first", first.Generation, nil); err != nil {
		t.Fatal(err)
	}
	dependents := graph("first").dependents(map[string]struct{}{"example.test/shared/a": {}})
	if graph("first") == shared || len(dependents) != 0 {
		t.Fatalf("after the import was removed, dependents = %v", dependents)
	}
	if graph("second") != shared {
		t.Fatal("an update of one checkout changed the graph of another")
	}
}

var methodScopeCases = []localReceiverCase{
	// Package z uses the same interface, but depends on no candidate.
	{name: "interface that embeds an external interface", sources: map[string]string{
		"dep/dep.go": `package dep

type Stringer interface{ String() string }

type Pair interface {
	String() string
	Pair()
}

type Text struct{}

func (*Text) String() string { return "" }
`,
		"p/p.go": `package p

import "example.com/dep"

type Wide interface{ dep.Stringer }

type Name struct{}

func (Name) String() string { return "" }

func Use(w Wide, n Name) { _ = w.String(); _ = n.String() }
`,
		"q/q.go": `package q

import (
	"example.com/dep"
	_ "example.com/m/p"
)

func Use(s dep.Stringer) { _ = s.String() }
`,
		"t/t.go": `package t

import (
	"example.com/dep"
	_ "example.com/m/q"
)

func Use(s dep.Stringer) { _ = s.String() }
`,
		"z/z.go": `package z

import "example.com/dep"

func Use(s dep.Stringer) { _ = s.String() }
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "n.|String()", want: []string{
			"p/p.go:11:34", "p/p.go:11:50", "p/p.go:9:13", "q/q.go:8:34", "t/t.go:8:34",
		}},
	}},
	// The target is declared in pp, which has no candidate, so its own call does
	// not count. Package z depends on pp only.
	{name: "method promoted from a workspace package", sources: map[string]string{
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}

func Use(t T) { t.M() }
`,
		"w/w.go": `package w

import "example.com/m/pp"

type W struct{ pp.T }

func (W) A() {}

func Use(w W, t pp.T) { w.M(); t.M() }
`,
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"x/x.go": `package x

import (
	"example.com/m/pp"
	_ "example.com/m/w"
)

func Use(t pp.T) { t.M() }
`,
		"y/y.go": `package y

import (
	_ "example.com/m/d"
	"example.com/m/pp"
)

func Use(t pp.T) { t.M() }
`,
		"z/z.go": `package z

import "example.com/m/pp"

func Use(t pp.T) { t.M() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|M()", want: []string{"d/d.go:4:2", "d/d.go:8:19", "x/x.go:8:22", "y/y.go:8:22"}},
	}},
	// Every workspace user of pp depends on a package with a candidate.
	{name: "candidate in the package of the target", sources: map[string]string{
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}

func Use(t T) { t.M() }

type Full struct{}

func (Full) M() {}
func (Full) A() {}
`,
		"w/w.go": `package w

import "example.com/m/pp"

type W struct{ pp.T }

func (W) A() {}
`,
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"z/z.go": `package z

import "example.com/m/pp"

func Use(t pp.T) { t.M() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|M()", want: []string{"d/d.go:4:2", "d/d.go:8:19", "pp/pp.go:7:19", "z/z.go:5:22"}},
	}},
	// Wrap has the queried method itself. That makes w a package with a
	// candidate, so the calls of X.M in w count.
	{name: "candidate that embeds the queried interface", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	M()
	A()
}
`,
		"w/w.go": `package w

import "example.com/m/d"

type Wrap struct{ d.R }

type X struct{}

func (X) M() {}

func Use(x X, w Wrap) { x.M(); w.M() }
`,
		"v/v.go": `package v

import "example.com/m/w"

type V struct{ w.X }

func (V) A() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\t|M()", want: []string{"d/d.go:4:2", "w/w.go:11:27", "w/w.go:11:34"}},
	}},
	{name: "no candidate in the package of the target", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	M()
	A()
}
`,
		"w/w.go": `package w

type X struct{}

func (X) M() {}

func Use(x X) { x.M() }
`,
		"v/v.go": `package v

import "example.com/m/w"

type V struct{ w.X }

func (V) A() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\t|M()", want: []string{"d/d.go:4:2"}},
	}},
	// The search of d compares each use by the type that declares the method,
	// and dep.Text does not correspond. Package q depends on d, so all its uses
	// count.
	{name: "candidate in the declaring package", sources: map[string]string{
		"dep/dep.go": `package dep

type Stringer interface{ String() string }

type Pair interface {
	String() string
	Pair()
}

type Text struct{}

func (*Text) String() string { return "" }
`,
		"d/d.go": `package d

import "example.com/dep"

type R interface {
	String() string
	A()
}

type S struct{ dep.Text }

func (S) A() {}

func Use(r R, s *S, t *dep.Text) { _ = r.String(); _ = s.String(); _ = t.String() }
`,
		"q/q.go": `package q

import (
	"example.com/dep"
	"example.com/m/d"
)

func Use(s *d.S, t *dep.Text) { _ = s.String(); _ = t.String() }
`,
		"z/z.go": `package z

import "example.com/dep"

func Use(t *dep.Text) { _ = t.String() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|String()", want: []string{"d/d.go:14:42", "d/d.go:6:2", "q/q.go:8:39", "q/q.go:8:55"}},
	}},
	// The external test of e depends on a variant of w that is rebuilt for it,
	// and not on w. gopls finds candidates only in w, so it does not search that
	// test.
	{name: "variant for the tests of another package", sources: map[string]string{
		"e/e.go": `package e

func E() {}
`,
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}
`,
		"w/w.go": `package w

import (
	"example.com/m/e"
	"example.com/m/pp"
)

type W struct{ pp.T }

func (W) A() { e.E() }

type Own struct{}

func (Own) M() {}
func (Own) A() {}
`,
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"e/x_test.go": `package e_test

import (
	"example.com/m/e"
	"example.com/m/pp"
	"example.com/m/w"
)

func use(t pp.T, o w.Own, x w.W) { t.M(); o.M(); x.M(); e.E() }
`,
		"e/e_test.go": `package e

func inner() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|M()", want: []string{"d/d.go:4:2", "d/d.go:8:19"}},
	}},
	// gopls starts from every variant of the declaring package, and the external
	// test of e depends on the variant that is rebuilt for it.
	{name: "declaring package rebuilt for the tests of another package", sources: map[string]string{
		"e/e.go": `package e

func E() {}
`,
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}
`,
		"w/w.go": `package w

import "example.com/m/pp"

type W struct{ pp.T }

func (W) A() {}
`,
		"d/d.go": `package d

import "example.com/m/e"

type R interface {
	M()
	A()
}

func Use(r R) { r.M(); e.E() }
`,
		"e/x_test.go": `package e_test

import (
	"example.com/m/d"
	"example.com/m/e"
	"example.com/m/pp"
)

func use(t pp.T, r d.R) { t.M(); r.M(); e.E() }
`,
		"e/e_test.go": `package e

func inner() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|M()", want: []string{"d/d.go:10:19", "d/d.go:6:2", "e/x_test.go:9:29", "e/x_test.go:9:36"}},
	}},
	// The test variant of u depends on w, and it contains u.go.
	{name: "ordinary file of a package whose test imports a candidate", sources: map[string]string{
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}
`,
		"w/w.go": `package w

import "example.com/m/pp"

type W struct{ pp.T }

func (W) A() {}
`,
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"u/u.go": `package u

import "example.com/m/pp"

func Use(t pp.T) { t.M() }
`,
		"u/u_test.go": `package u

import "example.com/m/w"

func use(x w.W) { x.M() }
`,
		"y/y.go": `package y

import "example.com/m/pp"

func Use(t pp.T) { t.M() }
`,
		"y/y_test.go": `package y

func inner() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|M()", want: []string{"d/d.go:4:2", "d/d.go:8:19", "u/u.go:5:22", "u/u_test.go:5:21"}},
	}},
	// Only the test variant of w has the candidate, and only the external test
	// package depends on that variant.
	{name: "candidate in a test file", sources: map[string]string{
		"dep/dep.go": `package dep

type Stringer interface{ String() string }

type Pair interface {
	String() string
	Pair()
}

type Text struct{}

func (*Text) String() string { return "" }
`,
		"d/d.go": `package d

type Name struct{}

func (Name) String() string { return "" }

func Use(n Name) { _ = n.String() }
`,
		"w/w.go": `package w

import "example.com/dep"

func Use(s dep.Stringer) { _ = s.String() }
`,
		"w/w_test.go": `package w

import "example.com/dep"

type Wide interface{ dep.Stringer }
`,
		"w/x_test.go": `package w_test

import (
	"example.com/dep"
	_ "example.com/m/w"
)

func use(s dep.Stringer) { _ = s.String() }
`,
		"x/x.go": `package x

import (
	"example.com/dep"
	_ "example.com/m/w"
)

func Use(s dep.Stringer) { _ = s.String() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "n.|String()", want: []string{"d/d.go:5:13", "d/d.go:7:26", "w/x_test.go:8:34"}},
	}},
	// Package y depends on d without its test files.
	{name: "method declared in a test file", sources: map[string]string{
		"pp/pp.go": `package pp

type T struct{}

func (T) M() {}
`,
		"w/w.go": `package w

import "example.com/m/pp"

type W struct{ pp.T }

func (W) A() {}
`,
		"d/d.go": `package d

func D() {}
`,
		"d/d_test.go": `package d

type R interface {
	M()
	A()
}

func use(r R) { r.M() }
`,
		"y/y.go": `package y

import (
	_ "example.com/m/d"
	"example.com/m/pp"
)

func Use(t pp.T) { t.M() }
`,
		"d/x_test.go": `package d_test

import (
	"example.com/m/d"
	"example.com/m/pp"
)

func use(t pp.T) { t.M(); d.D() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d_test.go", anchor: "r.|M()", want: []string{"d/d_test.go:4:2", "d/d_test.go:8:19", "d/x_test.go:8:22"}},
	}},
	// With its test files, d.T has both methods of the interfaces. Native gopls
	// compares the receiver as the queried file sees it, and in each variant of
	// d as that variant declares it.
	{name: "method added by a test file", sources: map[string]string{
		"d/d.go": `package d

type T struct{}

func (T) M() {}

type Own interface {
	M()
	A()
}

func Use(t T, o Own) {
	t.M()
	o.M()
}
`,
		"d/d_test.go": `package d

func (T) A() {}

func useInTest(t T, o Own) {
	t.M()
	o.M()
}
`,
		"d/x_test.go": `package d_test

import "example.com/m/d"

func use(t d.T, o d.Own) {
	t.M()
	o.M()
}
`,
		"e/e.go": `package e

type Wide interface {
	M()
	A()
}

func Use(w Wide) { w.M() }
`,
		"f/f.go": `package f

import "example.com/m/d"

func Use(t d.T) { t.M() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\tt.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d.go:5:10", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "f/f.go:5:21",
		}},
		{file: "d/d_test.go", anchor: "\tt.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d.go:5:10", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "d/x_test.go:7:4", "e/e.go:8:22", "f/f.go:5:21",
		}},
		{file: "d/x_test.go", anchor: "\tt.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d.go:5:10", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "d/x_test.go:7:4", "e/e.go:8:22", "f/f.go:5:21",
		}},
		{file: "f/f.go", anchor: "{ t.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d.go:5:10", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "f/f.go:5:21",
		}},
		{file: "e/e.go", anchor: "{ w.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "d/x_test.go:7:4", "e/e.go:4:2", "e/e.go:8:22", "f/f.go:5:21",
		}},
		{file: "d/d.go", anchor: "\to.|M()", want: []string{
			"d/d.go:13:4", "d/d.go:14:4", "d/d.go:8:2", "d/d_test.go:6:4", "d/d_test.go:7:4", "d/x_test.go:6:4", "d/x_test.go:7:4", "e/e.go:8:22", "f/f.go:5:21",
		}},
	}},
	// An unexported method has no cross-package search.
	{name: "unexported method", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	m()
	A()
}

type P interface {
	m()
	B()
}

type W interface {
	P
	A()
}

func Use(r R, p P, w W) { r.m(); p.m(); w.m() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|m()", want: []string{"d/d.go:18:29", "d/d.go:4:2"}},
	}},
	{name: "unexported method of an interface embedded elsewhere", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	m()
	A()
}

type P interface {
	m()
	B()
}

func Use(r R, p P) { r.m(); p.m() }
`,
		"w/w.go": `package w

import "example.com/m/d"

type W interface {
	d.P
	A()
}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "r.|m()", want: []string{"d/d.go:13:24", "d/d.go:4:2"}},
	}},
	// Native gopls leaves out the call on Box[string].
	{name: "instances of a generic type of the declaring package", sources: map[string]string{
		"d/d.go": `package d

type getter interface{ get() int }

type Box[T any] struct{ v T }

func (b Box[T]) get() T { return b.v }

type Num struct{}

func (Num) get() int { return 0 }

type Str struct{}

func (Str) get() string { return "" }

func Use(g getter, i Box[int], t Box[string], n Num, s Str) {
	g.get()
	i.get()
	t.get()
	n.get()
	s.get()
}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\tg.|get()", refusal: methodGenericInstanceUse},
		{file: "d/d.go", anchor: "\tn.|get()", want: []string{"d/d.go:11:12", "d/d.go:18:4", "d/d.go:21:4"}},
		{file: "d/d.go", anchor: "\ti.|get()", want: []string{"d/d.go:18:4", "d/d.go:19:4", "d/d.go:20:4", "d/d.go:7:17"}},
	}},
	// A method of an instance has no object path, so gopls searches only the
	// declaring package, whatever package the query comes from.
	{name: "instance of a generic type", sources: map[string]string{
		"g/g.go": `package g

type Box[T any] struct{ V T }

func (b Box[T]) Get() T { return b.V }

func (b *Box[T]) Set(v T) { b.V = v }

func Use(b Box[int], p *Box[string]) {
	b.Get()
	p.Get()
	p.Set("")
	_ = b.V
	_ = p.V
}

func F[T any](v T) T { return v }

func Call() { F(1); F[string]("") }
`,
		"h/h.go": `package h

import "example.com/m/g"

type Getter interface{ Get() int }

func Use(x Getter, b g.Box[int]) {
	x.Get()
	b.Get()
	b.Set(0)
	_ = b.V
	g.F(1)
	g.F[string]("")
}
`,
	}, queries: []localReceiverQuery{
		{file: "g/g.go", anchor: "\tb.|Get()", want: []string{"g/g.go:10:4", "g/g.go:11:4", "g/g.go:5:17"}},
		{file: "g/g.go", anchor: ") |Get() T", want: []string{"g/g.go:10:4", "g/g.go:11:4", "g/g.go:5:17", "h/h.go:8:4", "h/h.go:9:4"}},
		{file: "g/g.go", anchor: "\tp.|Set(", want: []string{"g/g.go:12:4", "g/g.go:7:18"}},
		{file: "h/h.go", anchor: "\tb.|Get()", want: []string{"g/g.go:10:4", "g/g.go:11:4", "g/g.go:5:17"}},
		{file: "h/h.go", anchor: "\tb.|Set(", want: []string{"g/g.go:12:4", "g/g.go:7:18"}},
	}},
	{name: "instances and corresponding types", sources: map[string]string{
		"d/d.go": `package d

type Getter[T any] interface{ Get() T }

type Box[T any] struct{ V T }

func (b Box[T]) Get() T { return b.V }

type Text struct{}

func (Text) Get() string { return "" }

func Use(g Getter[int], s Getter[string], i Box[int], t Box[string], x Text) {
	g.Get()
	s.Get()
	i.Get()
	t.Get()
	x.Get()
}
`,
		"h/h.go": `package h

import "example.com/m/d"

func Use(g d.Getter[int], i d.Box[int], t d.Box[string], x d.Text) {
	g.Get()
	i.Get()
	t.Get()
	x.Get()
}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\tg.|Get()", want: []string{
			"d/d.go:14:4", "d/d.go:15:4", "d/d.go:16:4", "d/d.go:17:4", "d/d.go:18:4", "d/d.go:3:31",
		}},
		{file: "d/d.go", anchor: "{ |Get() T", want: []string{
			"d/d.go:14:4", "d/d.go:15:4", "d/d.go:16:4", "d/d.go:17:4", "d/d.go:18:4", "d/d.go:3:31", "h/h.go:6:4", "h/h.go:7:4", "h/h.go:8:4", "h/h.go:9:4",
		}},
		{file: "h/h.go", anchor: "\tg.|Get()", want: []string{
			"d/d.go:14:4", "d/d.go:15:4", "d/d.go:16:4", "d/d.go:17:4", "d/d.go:18:4", "d/d.go:3:31",
		}},
		{file: "d/d.go", anchor: "\ti.|Get()", want: []string{
			"d/d.go:14:4", "d/d.go:15:4", "d/d.go:16:4", "d/d.go:17:4", "d/d.go:7:17",
		}},
	}},
	// Native gopls counts the call on Getter[int] in d, and not the one on
	// Getter[string]. Package z depends on no candidate.
	{name: "instances of an external generic interface", sources: map[string]string{
		"dep/dep.go": `package dep

type Stringer interface{ String() string }

type Getter[T any] interface{ Get() T }

type Pair interface {
	String() string
	Pair()
}
`,
		"d/d.go": `package d

import "example.com/dep"

type Getter interface {
	Get() int
}

func Use(g Getter, i dep.Getter[int], s dep.Getter[string]) {
	g.Get()
	i.Get()
	s.Get()
}
`,
		"e/e.go": `package e

import "example.com/dep"

type Both interface{ dep.Getter[int] }
`,
		"z/z.go": `package z

import "example.com/dep"

func Use(i dep.Getter[int]) { i.Get() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\tg.|Get()", refusal: methodExternalInterfaceUse},
	}},
	// Native gopls matches each method separately, so T is int in one and string
	// in the other.
	{name: "type parameters of an external interface", sources: map[string]string{
		"dep/dep.go": `package dep

type Stringer interface{ String() string }

type Pair[T any] interface {
	A(T)
	B(T)
}
`,
		"d/d.go": `package d

import "example.com/dep"

type C struct{}

func (C) A(int)    {}
func (C) B(string) {}

func Use[T any](c C, p dep.Pair[T], v T) {
	c.A(0)
	p.A(v)
}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "\tc.|A(0)", refusal: methodExternalInterfaceUse},
	}},
	// The index cannot prove that W[T] corresponds, and gopls counts the call of
	// X.M in w only because of W.
	{name: "undecided candidate that the result depends on", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"w/w.go": `package w

import "example.com/m/d"

type W[T ~int] struct {
	d.R
	v T
}

type X struct{}

func (X) M() {}

func Use(x X, w W[int]) {
	x.M()
	w.M()
}
`,
		"v/v.go": `package v

import "example.com/m/w"

type V struct{ w.X }

func (V) A() {}
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "{ r.|M()", refusal: methodConstraintInterface},
	}},
	{name: "undecided candidate that the result does not depend on", sources: map[string]string{
		"d/d.go": `package d

type R interface {
	M()
	A()
}

func Use(r R) { r.M() }
`,
		"w/w.go": `package w

import "example.com/m/d"

type W[T ~int] struct {
	d.R
	v T
}

func Use(w W[int]) { w.M() }
`,
	}, queries: []localReceiverQuery{
		{file: "d/d.go", anchor: "{ r.|M()", want: []string{"d/d.go:4:2", "d/d.go:8:19", "w/w.go:10:24"}},
	}},
}
