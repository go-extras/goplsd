package semanticindex

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type localReceiverQuery struct {
	// anchor locates the query: the identifier starts after its '|'.
	file, anchor string
	// want holds the locations of the pinned gopls v0.24.0, as
	// `gopls references -d file:line:column` prints them, without the end
	// column. A query that the index refuses names its refusal instead.
	want    []string
	refusal methodRefusal
}

type localReceiverCase struct {
	name string
	// sources holds the files of module example.com/m, which is the checkout.
	// Files below dep/ form module example.com/dep, a local replacement
	// outside the checkout and the workspace.
	sources map[string]string
	queries []localReceiverQuery
}

var localReceiverCases = []localReceiverCase{
	{name: "type parameter in another package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func Call[T interface{ Ping() }](v T) { v.Ping() }

func UseB() { Call(a.Pinger{}) }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24"}},
		{file: "b/b.go", anchor: "{ v.|Ping() }", want: []string{"a/a.go:7:24", "b/b.go:5:24", "b/b.go:5:43"}},
		{file: "b/b.go", anchor: "interface{ |Ping() }", want: []string{"a/a.go:7:24", "b/b.go:5:24", "b/b.go:5:43"}},
	}},
	{name: "type parameter in the declaring package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

func CallA[T interface{ Ping() }](v T) { v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "a/a.go:9:44"}},
		{file: "a/a.go", anchor: "{ v.|Ping() }", want: []string{"a/a.go:7:24", "a/a.go:9:25", "a/a.go:9:44"}},
	}},
	{name: "type parameter in the test variant", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"a/a_test.go": `package a

func callT[T interface{ Ping() }](v T) { v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "a/a_test.go:3:44"}},
	}},
	// A query on a constraint method has a cross-package search, which finds
	// the concrete method but not another package's type parameter.
	{name: "constraint method with a third package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func Call[T interface{ Ping() }](v T) { v.Ping() }

func UseB() { Call(a.Pinger{}); a.Pinger{}.Ping() }
`,
		"c/c.go": `package c

func Call2[U interface{ Ping() }](u U) { u.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "b/b.go", anchor: "{ v.|Ping() }", want: []string{"a/a.go:7:24", "b/b.go:5:24", "b/b.go:5:43", "b/b.go:7:44"}},
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "b/b.go:7:44"}},
		{file: "c/c.go", anchor: "{ u.|Ping() }", want: []string{"a/a.go:7:24", "b/b.go:7:44", "c/c.go:3:25", "c/c.go:3:44"}},
	}},
	{name: "function-local interface in another package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func Local(p a.Pinger) {
	type I interface{ Ping() }
	var i I = p
	i.Ping()
}
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24"}},
		{file: "b/b.go", anchor: "\ti.|Ping()", want: []string{"b/b.go:6:20", "b/b.go:8:4"}},
	}},
	{name: "function-local interface in the declaring package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

func LocalA(p Pinger) {
	type I interface{ Ping() }
	var i I = p
	i.Ping()
}
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:12:4", "a/a.go:5:15", "a/a.go:7:24"}},
	}},
	// v.Ping() selects Iface.Ping, a target through the package-level Iface.
	{name: "named constraint in another package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

type Iface interface{ Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func CallN[T a.Iface](v T) { v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "b/b.go:5:32"}},
	}},
	// Only the declaring package's uses of fmt.Stringer.String are references.
	{name: "external constraint in the declaring package", sources: map[string]string{
		"a/a.go": `package a

import "fmt"

type S struct{}

func (S) String() string { return "" }

func F[T fmt.Stringer](v T) { v.String() }
`,
		"b/b.go": `package b

import "fmt"

func G(s fmt.Stringer) { s.String() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (S) |String()", want: []string{"a/a.go:7:10", "a/a.go:9:33"}},
	}},
	// i.Ping() selects Iface.Ping, a target through the package-level Iface.
	{name: "function-local interface that embeds a package-level one", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

type Iface interface{ Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func Local(p a.Pinger) {
	type I interface{ a.Iface }
	var i I = p
	i.Ping()
}
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "b/b.go:8:4"}},
	}},
	// v.Ping() selects P.Ping. Native gopls compares P with Q, not the whole
	// constraint, and P does not correspond.
	{name: "constraint that embeds an interface without correspondence", sources: map[string]string{
		"a/a.go": `package a

type Q interface {
	Ping()
	X()
}

type P interface {
	Ping()
	Y()
}

func F[T interface {
	P
	X()
}](v T) {
	v.Ping()
}

func UseQ(q Q) { q.Ping() }

func UseP(p P) { p.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "\t|Ping()\n\tX()", want: []string{"a/a.go:20:20", "a/a.go:4:2"}},
	}},
	{name: "generic type parameter in another package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"b/b.go": `package b

type Box[T interface{ Ping() }] struct{ v T }

func (b Box[T]) Do() { b.v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24"}},
	}},
	{name: "generic type parameter in the declaring package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

type Box[T interface{ Ping() }] struct{ v T }

func (b Box[T]) Do() { b.v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:11:28", "a/a.go:5:15", "a/a.go:7:24"}},
	}},
	// x.Ping() in b selects the same method as v.Ping() in a, outside the
	// declaring package.
	{name: "alias constraint that another package uses", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }

type AP = interface{ Ping() }

func F[T AP](v T) { v.Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func G(x a.AP) { x.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:11:23", "a/a.go:5:15", "a/a.go:7:24"}},
	}},
	{name: "interface method and a type parameter in another package", sources: map[string]string{
		"a/a.go": `package a

type Pinger interface{ Ping() }

func UseA(p Pinger) { p.Ping() }
`,
		"b/b.go": `package b

func Call[T interface{ Ping() }](v T) { v.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "interface{ |Ping() }", want: []string{"a/a.go:3:24", "a/a.go:5:25"}},
	}},
	// l.Ping() selects Impl.Ping. Native gopls compares Impl with Q, not the
	// local struct, and Impl does not correspond.
	{name: "function-local struct with promoted methods", sources: map[string]string{
		"a/a.go": `package a

type Q interface {
	Ping()
	X()
}

type Impl struct{}

func (Impl) Ping() {}

type Other struct{}

func (Other) X() {}

func UseImpl() { Impl{}.Ping() }

func Local() {
	type local struct {
		Impl
		Other
	}
	var l local
	l.Ping()
}

func UseQ(q Q) { q.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "\t|Ping()\n\tX()", want: []string{"a/a.go:27:20", "a/a.go:4:2"}},
	}},
	// A method without an object path has no cross-package search: UseA's call
	// is not a reference, and pinger.Ping() in the declaring package is.
	{name: "function-local interface method", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"b/b.go": `package b

import "example.com/m/a"

func Local(pinger a.Pinger) {
	type Local interface{ Ping() }
	var local Local = pinger
	local.Ping()
	pinger.Ping()
}
`,
	}, queries: []localReceiverQuery{
		{file: "b/b.go", anchor: "\tlocal.|Ping()", want: []string{"b/b.go:6:24", "b/b.go:8:8", "b/b.go:9:9"}},
	}},
	{name: "instantiated generic constraint", sources: map[string]string{
		"a/a.go": `package a

type Getter[T any] interface{ Get() T }

type Impl struct{}

func (Impl) Get() int { return 0 }

func F[T Getter[int]](v T) { v.Get() }

func UseImpl() { Impl{}.Get() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Impl) |Get()", want: []string{"a/a.go:11:25", "a/a.go:7:13", "a/a.go:9:32"}},
	}},
	// The external test package is not a variant of the declaring package.
	// callX is unexported, so its constraint method has no object path, and a
	// query on it searches only the external test package.
	{name: "type parameter in the external test package", sources: map[string]string{
		"a/a.go": `package a

type Pinger struct{}

func (Pinger) Ping() {}

func UseA() { Pinger{}.Ping() }
`,
		"a/x_test.go": `package a_test

import "example.com/m/a"

func callX[T interface{ Ping() }](v T) { v.Ping() }

func useX() { callX(a.Pinger{}); a.Pinger{}.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Pinger) |Ping()", want: []string{"a/a.go:5:15", "a/a.go:7:24", "a/x_test.go:7:45"}},
		{file: "a/x_test.go", anchor: "{ v.|Ping() }", want: []string{"a/x_test.go:5:25", "a/x_test.go:5:44", "a/x_test.go:7:45"}},
	}},
	// Native gopls returns the declaration, v.Ping() and UseImpl's call. v.Ping()
	// selects the method of the embedded literal, which no candidate covers, so
	// the index refuses as it does for other anonymous interfaces.
	{name: "constraint that embeds an interface literal", sources: map[string]string{
		"a/a.go": `package a

type Impl struct{}

func (Impl) Ping() {}

func F[T interface {
	interface{ Ping() }
	X()
}](v T) {
	v.Ping()
}

func UseImpl() { Impl{}.Ping() }
`,
	}, queries: []localReceiverQuery{
		{file: "a/a.go", anchor: "func (Impl) |Ping()", refusal: methodAnonymousInterfaceUse},
	}},
}

// Native gopls finds a use of a method through a type parameter or a
// function-local type only in the declaring package of the queried method and
// its test variant. Its cross-package search consults an index of
// package-level types, and a method without an object path has no
// cross-package search at all. Package b's call v.Ping() in
// func Call[T interface{ Ping() }](v T) is therefore not a reference to
// package a's Pinger.Ping, while the same call in package a is.
func TestMethodReferencesThroughLocalReceivers(t *testing.T) {
	checkReceiverCases(t, localReceiverCases)
}

// checkReceiverCases attaches each case in every layout and compares its
// queries with the recorded locations of the pinned gopls.
func checkReceiverCases(t *testing.T, cases []localReceiverCase) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for _, layout := range []string{"plain", "dense", "postings"} {
		t.Run(layout, func(t *testing.T) {
			for _, item := range cases {
				t.Run(item.name, func(t *testing.T) {
					root := writeReceiverFixture(t, item.sources)
					engine := New(Config{GoExecutable: goExe, BuildKey: "local-receivers", Reuse: true, Tests: true, Layout: layout,
						Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
							"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
					attached, err := engine.Attach(t.Context(), "local-receivers", root, nil)
					if err != nil {
						t.Fatal(err)
					}
					for _, query := range item.queries {
						text := item.sources[query.file]
						at := strings.Index(text, strings.Replace(query.anchor, "|", "", 1))
						if at < 0 {
							t.Fatalf("cannot locate %q", query.anchor)
						}
						result, err := engine.Lookup(t.Context(), Query{Checkout: attached.Checkout, Generation: attached.Generation,
							File: query.file, Offset: at + strings.Index(query.anchor, "|"), IncludeDeclaration: true}, true)
						if query.refusal != methodSupported {
							if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), query.refusal.String()) {
								t.Fatalf("%s %q: references = %+v, %v; want refusal %q", query.file, query.anchor, result, err, query.refusal)
							}
							continue
						}
						if err != nil {
							t.Fatalf("%s %q: %v", query.file, query.anchor, err)
						}
						got := make([]string, 0, len(result.Locations))
						for _, location := range result.Locations {
							got = append(got, fmt.Sprintf("%s:%d:%d", location.File, location.StartLine+1, location.StartColumn+1))
						}
						slices.Sort(got)
						want := slices.Sorted(slices.Values(query.want))
						if !slices.Equal(got, want) {
							t.Errorf("%s %q: references = %v, want %v", query.file, query.anchor, got, want)
						}
					}
				})
			}
		})
	}
}

// writeReceiverFixture writes the modules of a localReceiverCase and returns
// the root of the checkout.
func writeReceiverFixture(t *testing.T, sources map[string]string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, dependency := filepath.Join(parent, "m"), filepath.Join(parent, "dep")
	declaration := "module example.com/m\n\ngo 1.26\n"
	for name, text := range sources {
		if file, external := strings.CutPrefix(name, "dep/"); external {
			writeDeclarationFixture(t, dependency, file, text)
			continue
		}
		writeDeclarationFixture(t, root, name, text)
	}
	if _, err := os.Stat(dependency); err == nil {
		writeDeclarationFixture(t, dependency, "go.mod", "module example.com/dep\n\ngo 1.26\n")
		declaration += "\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ../dep\n"
	}
	writeDeclarationFixture(t, root, "go.mod", declaration)
	return root
}
