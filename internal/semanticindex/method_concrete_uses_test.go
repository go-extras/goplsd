package semanticindex

import (
	"slices"
	"testing"
)

// externalConcreteDependency declares the concrete types that the cases of
// externalConcreteCases use from outside the workspace.
const externalConcreteDependency = `package dep

type Buffer struct{ n int }

func (b *Buffer) Read() int    { return b.n }
func (b *Buffer) Close() error { return nil }

type Value int

func (v Value) Read() int { return int(v) }

type Outer struct{ *Buffer }

type Alias = Buffer

type hidden struct{}

func (hidden) Read() int { return 0 }

func Hidden() hidden { return hidden{} }

type Box[T any] struct{ V T }

func (b *Box[T]) Read() T { return b.V }

type Map[K comparable, V any] struct{ m map[K]V }

func (m *Map[K, V]) Load(k K) V     { return m.m[k] }
func (m *Map[K, V]) Store(k K, v V) { m.m[k] = v }

type Pair[T any] struct{}

func (Pair[T]) A(T) {}
func (Pair[T]) B(T) {}
`

var externalConcreteCases = []localReceiverCase{
	{name: "standard library types", sources: map[string]string{
		"p/p.go": `package p

import (
	"bytes"
	"os"
)

type Reader interface{ Read([]byte) (int, error) }

type Failure interface{ Error() string }

type Other interface{ Read() int }

func Use(r Reader, b *bytes.Buffer, v bytes.Buffer, o Other) {
	r.Read(nil)
	b.Read(nil)
	v.Read(nil)
	o.Read()
}

func Fail(f Failure, p *os.PathError) { _, _ = f.Error(), p.Error() }
`,
		"q/q.go": `package q

import (
	"bytes"

	"example.com/m/p"
)

func Use(r p.Reader, b *bytes.Buffer) {
	r.Read(nil)
	b.Read(nil)
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tr.|Read(nil)", want: []string{
			"p/p.go:15:4", "p/p.go:16:4", "p/p.go:17:4", "p/p.go:8:24", "q/q.go:10:4",
		}},
		{file: "q/q.go", anchor: "\tr.|Read(nil)", want: []string{
			"p/p.go:15:4", "p/p.go:16:4", "p/p.go:17:4", "p/p.go:8:24", "q/q.go:10:4",
		}},
		{file: "p/p.go", anchor: "\to.|Read()", want: []string{"p/p.go:12:23", "p/p.go:18:4"}},
		{file: "p/p.go", anchor: "= f.|Error()", want: []string{"p/p.go:10:25", "p/p.go:21:50", "p/p.go:21:61"}},
	}},
	{name: "pointer, value, promoted, and unexported receivers", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Reader interface{ Read() int }

type Local = dep.Alias

func Use(r Reader, b *dep.Buffer, v dep.Value, o dep.Outer, l Local) {
	r.Read()
	b.Read()
	v.Read()
	o.Read()
	l.Read()
	dep.Hidden().Read()
	_ = b.Read
	_ = (*dep.Buffer).Read
}
`,
		"q/q.go": `package q

import (
	"example.com/dep"
	"example.com/m/p"
)

func Use(r p.Reader, b *dep.Buffer) {
	r.Read()
	b.Read()
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tr.|Read()", want: []string{
			"p/p.go:10:4", "p/p.go:11:4", "p/p.go:12:4", "p/p.go:13:4", "p/p.go:14:4", "p/p.go:15:15", "p/p.go:16:8", "p/p.go:17:20", "p/p.go:5:24", "q/q.go:9:4",
		}},
		{file: "q/q.go", anchor: "\tr.|Read()", want: []string{
			"p/p.go:10:4", "p/p.go:11:4", "p/p.go:12:4", "p/p.go:13:4", "p/p.go:14:4", "p/p.go:15:15", "p/p.go:16:8", "p/p.go:17:20", "p/p.go:5:24", "q/q.go:9:4",
		}},
	}},
	// A concrete type that lacks a method of the interface, or declares it with
	// another signature, does not correspond.
	{name: "interfaces without correspondence", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Wider interface {
	Read() int
	Missing()
}

type Text interface{ Read() string }

type ReadCloser interface {
	Read() int
	Close() error
}

func Use(w Wider, t Text, c ReadCloser, b *dep.Buffer, v dep.Value) {
	w.Read()
	t.Read()
	c.Read()
	b.Read()
	v.Read()
	b.Close()
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tw.|Read()", want: []string{"p/p.go:18:4", "p/p.go:6:2"}},
		{file: "p/p.go", anchor: "\tt.|Read()", want: []string{"p/p.go:10:22", "p/p.go:19:4"}},
		{file: "p/p.go", anchor: "\tc.|Read()", want: []string{"p/p.go:13:2", "p/p.go:20:4", "p/p.go:21:4"}},
		{file: "p/p.go", anchor: "\t|Close() error", want: []string{"p/p.go:14:2", "p/p.go:23:4"}},
	}},
	// A concrete type never corresponds to another concrete type.
	{name: "concrete method", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Mine struct{}

func (Mine) Read() int { return 0 }

func Use(m Mine, b *dep.Buffer) {
	m.Read()
	b.Read()
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tm.|Read()", want: []string{"p/p.go:10:4", "p/p.go:7:13"}},
	}},
	{name: "function-local interface and type parameter", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

func Local(b *dep.Buffer) {
	type local interface{ Read() int }
	var l local = b
	l.Read()
	b.Read()
}

func Call[T interface{ Close() error }](v T) { _ = v.Close() }

func More(b *dep.Buffer) { _ = b.Close() }
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tl.|Read()", want: []string{"p/p.go:6:24", "p/p.go:8:4", "p/p.go:9:4"}},
		{file: "p/p.go", anchor: "= v.|Close()", want: []string{"p/p.go:12:24", "p/p.go:12:54", "p/p.go:14:34"}},
	}},
	// The test variant is searched with its package. The external test package
	// is another package: its call is found only for an interface that it
	// declares itself.
	{name: "test variants", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Reader interface{ Read() int }

func Use(r Reader, b *dep.Buffer) {
	r.Read()
	b.Read()
}
`,
		"p/p_test.go": `package p

import "example.com/dep"

type testReader interface{ Read() int }

func useInTest(r Reader, t testReader, v dep.Value) {
	r.Read()
	t.Read()
	v.Read()
}
`,
		"p/x_test.go": `package p_test

import (
	"example.com/dep"
	"example.com/m/p"
)

type externalReader interface{ Read() int }

func useInExternalTest(r p.Reader, e externalReader, v dep.Value) {
	r.Read()
	e.Read()
	v.Read()
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tr.|Read()", want: []string{
			"p/p.go:5:24", "p/p.go:8:4", "p/p.go:9:4", "p/p_test.go:10:4", "p/p_test.go:8:4", "p/p_test.go:9:4", "p/x_test.go:11:4", "p/x_test.go:12:4",
		}},
		{file: "p/p_test.go", anchor: "\tt.|Read()", want: []string{
			"p/p.go:8:4", "p/p.go:9:4", "p/p_test.go:10:4", "p/p_test.go:5:28", "p/p_test.go:8:4", "p/p_test.go:9:4", "p/x_test.go:11:4", "p/x_test.go:12:4",
		}},
		{file: "p/x_test.go", anchor: "\te.|Read()", want: []string{
			"p/p.go:8:4", "p/p_test.go:8:4", "p/p_test.go:9:4", "p/x_test.go:11:4", "p/x_test.go:12:4", "p/x_test.go:13:4", "p/x_test.go:8:32",
		}},
	}},
	// Every instance corresponds, so the references of the generic method are
	// exact. The constraint of Map does not matter for an instance.
	{name: "generic instances", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Loader interface{ Load(string) int }

type Store interface {
	Load(string) int
	Store(string, int)
}

type Reader[T any] interface{ Read() T }

func Use(l Loader, s Store, r Reader[string], m *dep.Map[string, int], i dep.Box[int], b dep.Box[bool]) {
	l.Load("")
	s.Load("")
	r.Read()
	m.Load("")
	i.Read()
	b.Read()
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tl.|Load(", want: []string{"p/p.go:15:4", "p/p.go:16:4", "p/p.go:18:4", "p/p.go:5:24"}},
		{file: "p/p.go", anchor: "\ts.|Load(", want: []string{"p/p.go:15:4", "p/p.go:16:4", "p/p.go:18:4", "p/p.go:8:2"}},
		{file: "p/p.go", anchor: "\tr.|Read()", want: []string{"p/p.go:12:31", "p/p.go:17:4", "p/p.go:19:4", "p/p.go:20:4"}},
	}},
	// Native gopls returns only the calls on the instances that correspond. The
	// index keeps one list of references for the generic method.
	{name: "some generic instances", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Reader interface{ Read() int }

type Loader interface{ Load(string) int }

func Use(r Reader, l Loader, i dep.Box[int], s dep.Box[string], m *dep.Map[int, int]) {
	type local struct{ *dep.Map[string, int] }
	var x local
	r.Read()
	i.Read()
	s.Read()
	l.Load("")
	x.Load("")
	m.Load(0)
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tr.|Read()", refusal: methodExternalConcreteUse},
		{file: "p/p.go", anchor: "\tl.|Load(", refusal: methodExternalConcreteUse},
	}},
	// Native gopls matches a type parameter with any type, ignores its
	// constraint, and matches each method separately. The index refuses where it
	// cannot prove the same.
	{name: "generic code", sources: map[string]string{
		"dep/dep.go": externalConcreteDependency,
		"p/p.go": `package p

import "example.com/dep"

type Reader interface{ Read() int }

type Loader interface{ Load(string) int }

type Mixed interface {
	A(int)
	B(string)
}

func Use[K comparable, T any](r Reader, l Loader, m Mixed, b dep.Box[T], o *dep.Map[K, int], p dep.Pair[T], k K, t T) {
	r.Read()
	b.Read()
	l.Load("")
	o.Load(k)
	m.A(0)
	p.A(t)
}
`,
	}, queries: []localReceiverQuery{
		{file: "p/p.go", anchor: "\tr.|Read()", want: []string{"p/p.go:15:4", "p/p.go:16:4", "p/p.go:5:24"}},
		{file: "p/p.go", anchor: "\tl.|Load(", refusal: methodConstraintInterface},
		{file: "p/p.go", anchor: "\tm.|A(0)", refusal: methodExternalConcreteUse},
	}},
}

// Native gopls searches the declaring package of a queried method, and its
// test variant, for uses of every method whose receiver implements, or is
// implemented by, the queried receiver. For an interface method that
// includes a call on a concrete type that no workspace package declares,
// such as *bytes.Buffer. The index returns these calls too, and only from
// that package. The module cache and a local replacement give the same
// native answers.
func TestMethodReferencesOnExternalConcreteTypes(t *testing.T) {
	checkReceiverCases(t, externalConcreteCases)
}

// No query can need a use that corresponds to no interface method of its
// package, and a kept receiver names only the methods that such an interface
// requires.
func TestConcreteUsesKeepOnlyWhatAQueryNeeds(t *testing.T) {
	const text = `package fixture

import "example.test/dep"

type Reader interface{ Read() int }

type Closer interface{ Close() int }

func use(buffer *dep.Buffer, file dep.File) {
	buffer.Read()
	buffer.Close()
	buffer.Len()
	file.Read()
}
`
	const dependency = `package dep

type Buffer struct{}

func (*Buffer) Read() int    { return 0 }
func (*Buffer) Close() error { return nil }
func (*Buffer) Len() int     { return 0 }

type File struct{}

func (File) Read() string { return "" }
`
	index := queryPackagesFixture(t, "plain",
		fixturePackage{name: "example.test/dep", files: map[string]string{"dep/dep.go": dependency}},
		fixturePackage{name: "fixture", files: map[string]string{"fixture.go": text}, workspace: true})
	facts, ok := index.checkouts["fixture"].versions[1].base["fixture"].artifact.facts.(*plainFacts)
	if !ok {
		t.Fatal("fixture has no plain facts")
	}
	uses := facts.methods.concreteUses
	if len(uses) != 1 || uses[0].descriptor.id != "Read" || uses[0].symbol == "" {
		t.Fatalf("concrete uses = %+v, want only Buffer.Read", uses)
	}
	var methods []string
	for _, method := range uses[0].receiver.methods {
		methods = append(methods, method.id)
	}
	if !slices.Equal(methods, []string{"Close", "Read"}) {
		t.Fatalf("receiver methods = %v, want those that an interface of the package names", methods)
	}
}

// The index cannot return a corresponding use that it cannot name.
func TestConcreteUseWithoutASymbolRefuses(t *testing.T) {
	read := &methodDescriptor{id: "Read", fingerprint: "(func (tuple) (tuple int))"}
	text := &methodDescriptor{id: "Read", fingerprint: "(func (tuple) (tuple string))"}
	selected := methodFact{symbol: "fixture\x00object\x00Reader.UM0", descriptor: read,
		receiver: &receiverMethodSet{methods: []*methodDescriptor{read}, isInterface: true, searchCandidate: true}}
	for _, test := range []struct {
		method *methodDescriptor
		want   methodRefusal
	}{{read, methodExternalConcreteUse}, {text, methodSupported}} {
		methods := methodIndex{concreteUses: []methodFact{{descriptor: test.method,
			receiver: &receiverMethodSet{methods: []*methodDescriptor{test.method}, searchCandidate: true}}}}
		symbols, refusal := methods.concreteUseTargets(selected, map[string]struct{}{selected.symbol: {}})
		if len(symbols) != 0 || refusal != test.want {
			t.Errorf("use of %s = %v, %v; want %v", test.method.fingerprint, symbols, refusal, test.want)
		}
	}
}
