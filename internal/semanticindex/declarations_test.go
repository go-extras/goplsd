package semanticindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestEquivalentModuleMetadataKeepsArtifactsButRequiresObservedBytes(t *testing.T) {
	ctx := t.Context()
	root, engine := declarationTestIndex(t)
	mainMod := "module example.test/app\n\ngo 1.26.0\nrequire example.test/dep v0.0.0\nreplace example.test/dep => ./dep\n"
	depMod := "module example.test/dep\n\ngo 1.26.0\n"
	const source = "package app\nimport \"example.test/dep\"\nfunc Use() int { return dep.Marker() }\n"
	const declaration = "package dep\nfunc Marker() int { return 1 }\n"
	const sum = "example.test/unused v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"
	writeDeclarationFixture(t, root, "go.mod", mainMod)
	writeDeclarationFixture(t, root, "go.sum", sum)
	writeDeclarationFixture(t, root, "fixture.go", source)
	writeDeclarationFixture(t, root, "dep/go.mod", depMod)
	writeDeclarationFixture(t, root, "dep/decl.go", declaration)
	initial, err := engine.Attach(ctx, "checkout", root, nil)
	if err != nil || initial.Work.TypeChecks != 2 {
		t.Fatalf("baseline publication got %+v, %v", initial.Work, err)
	}
	query := Query{Checkout: initial.Checkout, Generation: initial.Generation,
		File: "fixture.go", Offset: strings.LastIndex(source, "Marker"), IncludeDeclaration: true}
	baseline, err := engine.Lookup(ctx, query, true)
	if err != nil || len(baseline.Locations) != 2 {
		t.Fatalf("baseline references got %+v, %v", baseline, err)
	}
	options := watch.Options{Roots: []string{root}, MaxFiles: 30, MaxBytes: 1 << 20, MaxRegistrations: 1}
	previous, err := watch.Scan(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", mainMod+"\n// Root annotation.\n")
	writeDeclarationFixture(t, root, "go.sum", strings.Replace(sum, "h1:A", "h1:B", 1))
	writeDeclarationFixture(t, root, "dep/go.mod", depMod+"\n// Dependency annotation.\n")
	_, err = engine.Reconcile(ctx, initial.Checkout, initial.Generation, watch.Snapshot{}, previous, ExternalObservation{}, nil, func(context.Context) error {
		t.Fatal("verification accepted declarations that changed after observation")
		return nil
	})
	if !errors.Is(err, ErrInputsChanged) || engine.number != initial.Generation {
		t.Fatalf("inconsistent declaration observation advanced the generation, error = %v", err)
	}
	current, err := watch.Scan(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	next, err := engine.Reconcile(ctx, initial.Checkout, initial.Generation, watch.Snapshot{}, current, ExternalObservation{}, nil, func(ctx context.Context) error { return ctx.Err() })
	if err != nil || next.Work.Hits != 2 || next.Work.TypeChecks != 0 || next.Work.Parses != 0 || next.Work.Misses != 0 {
		t.Fatalf("equivalent selected graph got work %+v, %v", next.Work, err)
	}
	query.Generation = next.Generation
	refs, err := engine.Lookup(ctx, query, true)
	if err != nil || !slices.Equal(refs.Locations, baseline.Locations) {
		t.Fatalf("verified graph changed its answer: %+v, %v", refs, err)
	}

	// A changed language version must invalidate the dependency and importer.
	writeDeclarationFixture(t, root, "dep/go.mod", strings.Replace(depMod, "1.26.0", "1.25.0", 1))
	language, err := engine.Update(ctx, next.Checkout, next.Generation, nil)
	if err != nil || language.Work.TypeChecks != 2 {
		t.Fatalf("changed dependency language got work %+v, %v", language.Work, err)
	}
	// The selected replacement path and its definition position changed.
	writeDeclarationFixture(t, root, "other/go.mod", depMod)
	writeDeclarationFixture(t, root, "other/decl.go", strings.Replace(declaration, "func", "\nfunc", 1))
	writeDeclarationFixture(t, root, "go.mod", strings.Replace(mainMod, "./dep", "./other", 1))
	changed, err := engine.Update(ctx, language.Checkout, language.Generation, nil)
	if err != nil || changed.Work.TypeChecks != 2 {
		t.Fatalf("changed replacement got work %+v, %v", changed.Work, err)
	}
	query.Generation = changed.Generation
	definition, err := engine.Lookup(ctx, query, false)
	if err != nil || len(definition.Locations) != 1 || definition.Locations[0].File != "other/decl.go" || definition.Locations[0].StartLine != 2 {
		t.Fatalf("changed replacement returned %+v, %v", definition, err)
	}
}

func BenchmarkReconcileModuleAnnotation(b *testing.B) {
	root, engine := declarationTestIndex(b)
	const packages = 160
	const mod = "module example.test/annotation\n\ngo 1.26.0\n"
	writeDeclarationFixture(b, root, "go.mod", mod)
	var source strings.Builder
	source.WriteString("package example\n")
	for i := range 32 {
		fmt.Fprintf(&source, "func Export%d(x int) int { y := x + %d; return y * 2 }\n", i, i)
	}
	for i := range packages {
		writeDeclarationFixture(b, root, fmt.Sprintf("p%03d/fixture.go", i), source.String())
	}
	ctx := b.Context()
	current, err := engine.Attach(ctx, "checkout", root, nil)
	if err != nil || current.Work.TypeChecks != packages {
		b.Fatalf("initial build got %d type checks, %v", current.Work.TypeChecks, err)
	}
	options := watch.Options{Roots: []string{root}, MaxFiles: 512, MaxBytes: 16 << 20, MaxRegistrations: 1}
	var edits, checks, reparses int
	for b.Loop() {
		b.StopTimer()
		edits++
		writeDeclarationFixture(b, root, "go.mod", fmt.Sprintf("%s\n// Annotation %d.\n", mod, edits))
		inputs, err := watch.Scan(ctx, options)
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		current, err = engine.Reconcile(ctx, current.Checkout, current.Generation, watch.Snapshot{}, inputs, ExternalObservation{}, nil, func(ctx context.Context) error { return ctx.Err() })
		if err != nil {
			b.Fatal(err)
		}
		checks += current.Work.TypeChecks
		reparses += current.Work.Parses
	}
	b.ReportMetric(float64(checks)/float64(b.N), "type-checks/op")
	b.ReportMetric(float64(reparses)/float64(b.N), "parses/op")
}

func declarationTestIndex(t testing.TB) (string, *Engine) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root, New(Config{GoExecutable: goExe, BuildKey: "declaration-fixture", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
}

func writeDeclarationFixture(t testing.TB, root, name, data string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G703 -- All paths are within this test's owned fixture.
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}
