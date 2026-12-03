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
`
	const initialConsumer = `package a

import "example.test/keys/b"

func Use(item b.Item) int {
	item.Method()
	return item.X + item.Y
}
`
	const changedConsumer = `package a

import "example.test/keys/b"

func Use(item b.Item) int {
	item.Method()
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
	return point.X + point.Y
}
`
	const changed = `package a

import "image"

func Coordinate(point image.Point) int {
	return point.X - point.Y
}
`

	root, engine := declarationTestIndex(t)
	writeDeclarationFixture(t, root, "go.mod", module)
	writeDeclarationFixture(t, root, "a/a.go", initial)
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
}
