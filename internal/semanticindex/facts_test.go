package semanticindex

import (
	"go/token"
	"go/types"
	"strings"
	"testing"
)

func TestCompleteImportedPackagePreservesIdentity(t *testing.T) {
	newBatch := func() *packageBatch {
		return &packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)}}
	}
	cold := newBatch()
	build := func(name, text string) *artifact {
		t.Helper()
		a, err := cold.check(packageVersion{
			input:   packageInput{Name: name, ImportPath: name},
			sources: []source{{name: name + ".go", data: []byte(text)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	dependency := build("dependency", "package dependency; type T struct{}; const Other = 42")
	primary := build("primary", "package primary; import \"dependency\"; func First() dependency.T { return dependency.T{} }")

	warm := newBatch()
	warm.artifacts["dependency"] = dependency
	warm.artifacts["primary"] = primary
	pkg, err := warm.load("primary")
	if err != nil {
		t.Fatal(err)
	}
	partial := warm.packages["dependency"]
	if partial == nil || partial.Complete() {
		t.Fatal("loading the export did not create the expected incomplete dependency")
	}
	completed, err := warm.load("dependency")
	if err != nil {
		t.Fatal(err)
	}
	if completed != partial || !completed.Complete() || completed.Scope().Lookup("Other") == nil {
		t.Fatal("dependency was returned without completing the same package identity")
	}
	signature, ok := pkg.Scope().Lookup("First").Type().(*types.Signature)
	if !ok {
		t.Fatal("fixture declaration has no function signature")
	}
	result := signature.Results().At(0).Type()
	if !types.Identical(result, completed.Scope().Lookup("T").Type()) {
		t.Fatal("rehydration changed named type identity")
	}
}

func queryFixture(t *testing.T, layout, text string) *Engine {
	t.Helper()
	batch := &packageBatch{
		fset: token.NewFileSet(), packages: make(map[string]*types.Package),
		artifacts: make(map[string]*artifact), stats: &Work{StageNanos: make(map[string]int64)},
		layout: layout,
	}
	payload, err := batch.check(packageVersion{
		input:   packageInput{Name: "fixture", ImportPath: "fixture"},
		sources: []source{{name: "fixture.go", data: []byte(text)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := packageSet{"fixture": {artifact: payload, workspace: true}}
	current := &snapshot{packageSnapshot: packageSnapshot{base: base}, checkout: "fixture", number: 1}
	return &Engine{checkouts: map[string]*checkout{
		"fixture": {current: 1, versions: map[uint64]*snapshot{1: current}},
	}}
}

func fixtureQuery(text, anchor string, shift int) Query {
	return Query{Checkout: "fixture", Generation: 1, File: "fixture.go",
		Offset: strings.Index(text, anchor) + shift, IncludeDeclaration: true}
}

func TestExactLexicalAndEmbeddedReferences(t *testing.T) {
	const text = `package fixture

type Embedded struct{}
type Holder struct{ Embedded }

func switchCase(input any) int {
	var _ int
	switch v := input.(type) {
	case int:
		return v
	case string:
		return len(v)
	}
	return 0
}
`
	for _, name := range []string{"plain", "dense", "postings"} {
		t.Run(name, func(t *testing.T) {
			index := queryFixture(t, name, text)
			for _, item := range []struct {
				anchor string
				shift  int
				count  int
			}{{"v :=", 0, 3}, {"return v", len("return "), 3}, {"struct{ Embedded", len("struct{ "), 2}} {
				request := fixtureQuery(text, item.anchor, item.shift)
				definition, err := index.Lookup(t.Context(), request, false)
				if err != nil {
					t.Fatal(err)
				}
				references, err := index.Lookup(t.Context(), request, true)
				if err != nil {
					t.Fatal(err)
				}
				if got := len(definition.Locations); got != 1 {
					t.Fatalf("%s has %d definitions", item.anchor, got)
				}
				if got := len(references.Locations); got != item.count {
					t.Fatalf("%s has %d references, want %d", item.anchor, got, item.count)
				}
			}
			if _, err := index.Lookup(t.Context(), fixtureQuery(text, "_ int", 0), false); err == nil {
				t.Fatal("blank identifier has no binding")
			}
		})
	}
}

func TestMappedOccurrencesCannotClaimCompleteResults(t *testing.T) {
	const text = `package fixture
func Plain() {}
func Before() { Plain() }
//line original.go:40:1
func Mapped() { Plain() }
`
	for _, name := range []string{"plain", "dense", "postings"} {
		t.Run(name, func(t *testing.T) {
			index := queryFixture(t, name, text)
			if _, err := index.Lookup(t.Context(), fixtureQuery(text, "Plain()", 0), true); err == nil {
				t.Fatal("reporting complete references would hide source mapping")
			}
			if _, err := index.Lookup(t.Context(), fixtureQuery(text, "Mapped()", 0), false); err == nil {
				t.Fatal("mapped definition incorrectly used its physical location")
			}
			if _, err := index.Lookup(t.Context(), fixtureQuery(text, "Before()", 0), true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
