package semanticindex

import (
	"slices"
	"strings"
	"testing"
)

func TestEngineReusesExportStableMethodAndFieldKeys(t *testing.T) {
	const module = "module example.test/keys\n\ngo 1.26.0\n"
	const dependency = `package b

type Item struct {
	X, Y int
}

func (Item) Method() {}

type Box[T any] struct{ Value T }
func (Box[T]) Get() T { var zero T; return zero }
type IntGetter interface{ Get() int }

type StructuralReader interface{ Apply(interface{ Read() int }) }
type StructuralItem struct{}
func (StructuralItem) Apply(interface{ Read() int }) {}

type AliasPinger = interface{ Ping() }
type Pinger struct{}
func (Pinger) Ping() {}
`
	const initialConsumer = `package a

import "example.test/keys/b"

func Use(item b.Item, box b.Box[int], getter b.IntGetter, read b.StructuralReader,
	reader b.StructuralItem, alias b.AliasPinger, pinger b.Pinger) int {
	item.Method()
	_ = box.Get()
	_ = getter.Get()
	read.Apply(nil)
	reader.Apply(nil)
	alias.Ping()
	pinger.Ping()
	return item.X + item.Y
}
`
	const changedConsumer = `package a

import "example.test/keys/b"

func Use(item b.Item, box b.Box[int], getter b.IntGetter, read b.StructuralReader,
	reader b.StructuralItem, alias b.AliasPinger, pinger b.Pinger) int {
	item.Method()
	_ = box.Get()
	_ = getter.Get()
	read.Apply(nil)
	reader.Apply(nil)
	alias.Ping()
	pinger.Ping()
	return item.X - item.Y
}
`

	root, engine := declarationTestIndex(t)
	writeDeclarationFixture(t, root, "go.mod", module)
	writeDeclarationFixture(t, root, "a/a.go", initialConsumer)
	writeDeclarationFixture(t, root, "b/b.go", dependency)

	initial, err := engine.Attach(t.Context(), "checkout", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "a/a.go", changedConsumer)
	updated, err := engine.Update(t.Context(), initial.Checkout, initial.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Work.TypeChecks != 1 || updated.Work.Hits == 0 {
		t.Fatalf("consumer update did not rehydrate the unchanged dependency: %+v", updated.Work)
	}

	query := func(file string, offset int, includeDeclaration bool) []Span {
		t.Helper()
		result, err := engine.Lookup(t.Context(), Query{
			Checkout: updated.Checkout, Generation: updated.Generation,
			File: file, Offset: offset, IncludeDeclaration: includeDeclaration,
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		return result.Locations
	}
	assertDeclarationAndUse := func(name string, offset int) {
		t.Helper()
		locations := query("b/b.go", offset, true)
		if len(locations) != 2 || locations[0].File != "a/a.go" || locations[1].File != "b/b.go" {
			t.Fatalf("%s references after dependency rehydration = %+v, want consumer use and dependency declaration", name, locations)
		}
	}
	assertDeclarationAndUse("X", strings.Index(dependency, "X, Y int"))
	assertDeclarationAndUse("Y", strings.Index(dependency, "X, Y int")+len("X, "))
	assertDeclarationAndUse("Method", strings.Index(dependency, "Method"))
	assertMethodReferences := func(name, anchor string, offset, want int) {
		t.Helper()
		locations := query("b/b.go", strings.Index(dependency, anchor)+offset, true)
		if len(locations) != want {
			t.Fatalf("%s references after dependency rehydration = %+v, want %d locations", name, locations, want)
		}
	}
	assertMethodReferences("generic Get", "Get() T", 0, 3)
	assertMethodReferences("structural Apply", "Apply(interface{ Read() int })", 0, 3)
	assertMethodReferences("alias Ping", "Ping() }", 0, 3)

	xUses := query("a/a.go", strings.Index(changedConsumer, "item.X")+len("item."), false)
	yUses := query("a/a.go", strings.Index(changedConsumer, "item.Y")+len("item."), false)
	if len(xUses) != 1 || len(yUses) != 1 || slices.Equal(xUses, yUses) {
		t.Fatalf("same-line field references collided after dependency rehydration: X=%+v Y=%+v", xUses, yUses)
	}
}

func TestEngineKeepsCompilerExportFieldsDistinct(t *testing.T) {
	const module = "module example.test/compilerkeys\n\ngo 1.26.0\n"
	const initial = `package a

import "image"

func Coordinate(point image.Point) int {
	_ = point.Add(image.Point{})
	return point.X + point.Y
}
`
	const changed = `package a

import "image"

func Coordinate(point image.Point) int {
	_ = point.Add(image.Point{})
	return point.X - point.Y
}
`

	root, engine := declarationTestIndex(t)
	writeDeclarationFixture(t, root, "go.mod", module)
	writeDeclarationFixture(t, root, "a/a.go", initial)
	buildDependencies(t, engine.environment, root)
	attached, err := engine.Attach(t.Context(), "checkout", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "a/a.go", changed)
	updated, err := engine.Update(t.Context(), attached.Checkout, attached.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Work.CompilerExportLoads == 0 {
		t.Fatalf("image.Point did not exercise compilerExport: %+v", updated.Work)
	}

	query := func(offset int) []Span {
		t.Helper()
		result, err := engine.Lookup(t.Context(), Query{
			Checkout: updated.Checkout, Generation: updated.Generation,
			File: "a/a.go", Offset: offset,
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		return result.Locations
	}
	xUses := query(strings.Index(changed, "point.X") + len("point."))
	yUses := query(strings.Index(changed, "point.Y") + len("point."))
	if len(xUses) != 1 || len(yUses) != 1 || slices.Equal(xUses, yUses) {
		t.Fatalf("compiler-export fields image.Point.X and image.Point.Y collided: X=%+v Y=%+v", xUses, yUses)
	}
	// This engine did not verify the sources of package image, so it refuses a
	// reference query on its method. The facts must still hold the use.
	current, err := engine.find(Query{Checkout: updated.Checkout, Generation: updated.Generation})
	if err != nil {
		t.Fatal(err)
	}
	var addUses []Span
	current.eachPackage(func(_ string, pkg binding) bool {
		if pkg.workspace {
			if selected, ok := pkg.artifact.facts.lookup("a/a.go", strings.Index(changed, "point.Add")+len("point.")); ok {
				addUses = append(addUses, pkg.artifact.facts.references(selected.symbol)...)
			}
		}
		return true
	})
	if len(addUses) != 1 || addUses[0].File != "a/a.go" {
		t.Fatalf("compiler-export method image.Point.Add lost its use: %+v", addUses)
	}
}
