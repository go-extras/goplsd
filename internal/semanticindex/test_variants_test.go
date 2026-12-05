package semanticindex

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTestVariantsAreDistinctCompleteAndIncremental(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "test-variants", Reuse: true, Tests: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	create := func() string {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeVariantFile(t, root, "go.mod", "module example.test/variants\n\ngo 1.26.11\n")
		writeVariantFile(t, root, "library/library.go", variantProduction)
		writeVariantFile(t, root, "library/internal_test.go", variantInternalTest)
		writeVariantFile(t, root, "library/external_test.go", variantExternalTest)
		writeVariantFile(t, root, "library/tagged_test.go", variantTaggedTest)
		writeVariantFile(t, root, "testonly/helper.go", "package testonly\nfunc Helper() int { return 2 }\n")
		return root
	}
	root := create()
	first, err := engine.Attach(t.Context(), "first", root, []string{"testtag"})
	if err != nil {
		t.Fatal(err)
	}
	packages := engine.checkouts["first"].versions[first.Generation].materialize()
	for _, path := range []string{
		"example.test/variants/library",
		"example.test/variants/library [example.test/variants/library.test]",
		"example.test/variants/library_test [example.test/variants/library.test]",
	} {
		if packages[path].artifact == nil {
			t.Fatalf("test variant %q is absent", path)
		}
	}
	if packages["example.test/variants/library.test"].artifact != nil {
		t.Fatal("generated test main was indexed")
	}
	query := func(checkout string, generation uint64, file, text, identifier string, references bool) Result {
		t.Helper()
		result, err := engine.Lookup(t.Context(), Query{Checkout: checkout, Generation: generation,
			File: file, Offset: strings.Index(text, identifier), IncludeDeclaration: true}, references)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	production := query("first", first.Generation, "library/library.go", variantProduction, "Production", true)
	if len(production.Locations) != 8 {
		t.Fatalf("production references = %d, want 8: %+v", len(production.Locations), production.Locations)
	}
	counts := make(map[string]int)
	for _, location := range production.Locations {
		counts[location.File]++
	}
	if counts["library/library.go"] != 1 || counts["library/internal_test.go"] != 2 ||
		counts["library/external_test.go"] != 4 || counts["library/tagged_test.go"] != 1 {
		t.Fatalf("unexpected test-inclusive references: %v", counts)
	}
	helper := query("first", first.Generation, "library/external_test.go", variantExternalTest, "Helper", false)
	if len(helper.Locations) != 1 || helper.Locations[0].File != "testonly/helper.go" {
		t.Fatalf("test-only import definition = %+v", helper.Locations)
	}
	internal := query("first", first.Generation, "library/internal_test.go", variantInternalTest, "InternalHelper", false)
	if len(internal.Locations) != 1 || internal.Locations[0].File != "library/internal_test.go" {
		t.Fatalf("internal-test definition = %+v", internal.Locations)
	}

	secondRoot := create()
	second, err := engine.Attach(t.Context(), "second", secondRoot, []string{"testtag"})
	if err != nil {
		t.Fatal(err)
	}
	if second.Work.Hits == 0 || second.Work.TypeChecks != 0 {
		t.Fatalf("identical test variants were not reused: %+v", second.Work)
	}

	const added = "package library\nfunc AddedForTest() int { return Production() }\n"
	writeVariantFile(t, root, "library/added_test.go", added)
	updated, err := engine.Update(t.Context(), "first", first.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	addedDefinition := query("first", updated.Generation, "library/added_test.go", added, "AddedForTest", false)
	if len(addedDefinition.Locations) != 1 || addedDefinition.Locations[0].File != "library/added_test.go" {
		t.Fatalf("added test definition = %+v", addedDefinition.Locations)
	}
	production = query("first", updated.Generation, "library/library.go", variantProduction, "Production", true)
	if len(production.Locations) != 9 {
		t.Fatalf("references after adding a test = %d, want 9", len(production.Locations))
	}

	if err := os.Rename(filepath.Join(root, "library", "added_test.go"), filepath.Join(root, "library", "renamed_test.go")); err != nil {
		t.Fatal(err)
	}
	renamed, err := engine.Update(t.Context(), "first", updated.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	renamedDefinition := query("first", renamed.Generation, "library/renamed_test.go", added, "AddedForTest", false)
	if len(renamedDefinition.Locations) != 1 || renamedDefinition.Locations[0].File != "library/renamed_test.go" {
		t.Fatalf("renamed test definition = %+v", renamedDefinition.Locations)
	}
	if err := os.Remove(filepath.Join(root, "library", "renamed_test.go")); err != nil {
		t.Fatal(err)
	}
	removed, err := engine.Update(t.Context(), "first", renamed.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.Lookup(t.Context(), Query{Checkout: "first", Generation: removed.Generation,
		File: "library/renamed_test.go", Offset: strings.Index(added, "AddedForTest")}, false)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("deleted test query returned %v", err)
	}
	changedHelper := "package testonly\nfunc ChangedHelper() int { return 2 }\n"
	changedExternal := strings.ReplaceAll(variantExternalTest, "Helper", "ChangedHelper")
	writeVariantFile(t, root, "testonly/helper.go", changedHelper)
	writeVariantFile(t, root, "library/external_test.go", changedExternal)
	dependencyUpdated, err := engine.Update(t.Context(), "first", removed.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	production = query("first", dependencyUpdated.Generation, "library/library.go", variantProduction, "Production", true)
	if len(production.Locations) != 8 {
		t.Fatalf("references after test-only API change = %d, want 8: %+v", len(production.Locations), production.Locations)
	}
	changedImport := query("first", dependencyUpdated.Generation, "library/external_test.go", changedExternal, "ChangedHelper", false)
	if len(changedImport.Locations) != 1 || changedImport.Locations[0].File != "testonly/helper.go" {
		t.Fatalf("changed test-only import definition = %+v", changedImport.Locations)
	}

	shifted := "package library\n\n" + strings.TrimPrefix(variantInternalTest, "package library\n")
	writeVariantFile(t, secondRoot, "library/internal_test.go", shifted)
	secondUpdated, err := engine.Update(t.Context(), "second", second.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	firstDefinition := query("first", dependencyUpdated.Generation, "library/internal_test.go", variantInternalTest, "InternalHelper", false)
	secondDefinition := query("second", secondUpdated.Generation, "library/internal_test.go", shifted, "InternalHelper", false)
	if slices.Equal(firstDefinition.Locations, secondDefinition.Locations) || firstDefinition.Locations[0].StartLine == secondDefinition.Locations[0].StartLine {
		t.Fatalf("divergent worktrees mixed test positions: first=%+v second=%+v", firstDefinition, secondDefinition)
	}
}

func writeVariantFile(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

const variantProduction = `package library

func Production() int { return 1 }
`

const variantInternalTest = `package library

import "testing"

func TestInternal(t *testing.T) { _ = Production() }
func InternalHelper() int { return Production() }
`

const variantExternalTest = `package library_test

import (
	"testing"

	library "example.test/variants/library"
	"example.test/variants/testonly"
)

func TestExternal(t *testing.T) { _, _ = library.Production(), testonly.Helper() }
func BenchmarkProduction(b *testing.B) { _ = library.Production() }
func FuzzProduction(f *testing.F) { f.Fuzz(func(t *testing.T) { _ = library.Production() }) }
func ExampleProduction() { _ = library.Production() }
`

const variantTaggedTest = `//go:build testtag

package library

func TaggedHelper() int { return Production() }
`
