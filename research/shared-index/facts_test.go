package main

import (
	"go/token"
	"go/types"
	"testing"
)

func TestCompleteImportedPackagePreservesIdentity(t *testing.T) {
	newBatch := func() *packageBatch {
		return &packageBatch{fset: token.NewFileSet(), packages: make(map[string]*types.Package),
			artifacts: make(map[string]*artifact), stats: &metrics{StageNanos: make(map[string]int64)}}
	}
	cold := newBatch()
	build := func(name, text string) *artifact {
		t.Helper()
		a, err := cold.check(packageVersion{
			input:   packageInput{Name: name, ImportPath: name},
			sources: []source{{name + ".go", []byte(text)}},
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
	result := pkg.Scope().Lookup("First").Type().(*types.Signature).Results().At(0).Type()
	if !types.Identical(result, completed.Scope().Lookup("T").Type()) {
		t.Fatal("rehydration changed named type identity")
	}
}
