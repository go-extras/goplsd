package semanticindex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestObservedBuildConfirmsOnlyChangedExternalInputsOrMetadata(t *testing.T) {
	ctx := t.Context()
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 30, 1<<20
	dep, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const source = "package app\nimport \"example.test/dep\"\nfunc Lookup() int { return dep.Value() }\nfunc Use() int { return Lookup() }\n"
	const dependency = "package dep\nfunc Value() int { return 1 }\n"
	declaration := fmt.Sprintf("module example.test/app\n\ngo 1.26.0\nrequire example.test/dep v0.0.0\nreplace example.test/dep => %q\n", filepath.ToSlash(dep))
	writeDeclarationFixture(t, root, "go.mod", declaration)
	writeDeclarationFixture(t, root, "fixture.go", source)
	writeDeclarationFixture(t, dep, "go.mod", "module example.test/dep\n\ngo 1.26.0\n")
	writeDeclarationFixture(t, dep, "value.go", dependency)
	options := watch.Options{Roots: []string{root}, MaxFiles: 30, MaxBytes: 1 << 20, MaxRegistrations: 1}
	observe := func() watch.Snapshot {
		inputs, err := watch.Scan(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	attach := func(id string, wantJobs, wantMatches int) Publication {
		t.Helper()
		result, err := engine.AttachObserved(ctx, id, root, nil, observe())
		if err != nil || result.Work.MetadataJobs != wantJobs || result.Work.MetadataMatches != wantMatches {
			t.Fatalf("attach %s got work %+v and error %v", id, result.Work, err)
		}
		current, err := engine.Current(ctx, id, result.Generation)
		if err != nil || !current {
			t.Fatalf("attach %s external proof: current=%t error=%v", id, current, err)
		}
		return result
	}
	old := attach("original", 2, 0)
	release := engine.HoldForReplacement(old.Checkout)
	if release == nil {
		t.Fatal("replacement did not capture the prior snapshot")
	}
	t.Cleanup(release)
	if err := engine.Release(ctx, old.Checkout, old.Generation); err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", declaration+"\n// Same package metadata.\n")
	replacement := attach("replacement", 1, 1)
	if replacement.Work.Hits != 2 || replacement.Work.TypeChecks != 0 {
		t.Fatalf("metadata match lost package reuse: %+v", replacement.Work)
	}
	query := Query{Checkout: replacement.Checkout, Generation: replacement.Generation,
		File: "fixture.go", Offset: strings.LastIndex(source, "Lookup")}
	if result, err := engine.Lookup(ctx, query, false); err != nil || len(result.Locations) != 1 || result.Locations[0].StartLine != 2 {
		t.Fatalf("replacement definition: result=%+v error=%v", result, err)
	}
	release()

	// Equal size and mtime still require a new external revision and confirmation.
	name := filepath.Join(dep, "value.go")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, dep, "value.go", strings.Replace(dependency, "return 1", "return 2", 1))
	if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	update := func(base Publication, wantJobs, wantMatches int) Publication {
		t.Helper()
		next, err := engine.Reconcile(ctx, base.Checkout, base.Generation, observe(), func(ctx context.Context) error { return ctx.Err() })
		if err != nil || next.Work.MetadataJobs != wantJobs || next.Work.MetadataMatches != wantMatches {
			t.Fatalf("reconcile got work %+v and error %v", next.Work, err)
		}
		return next
	}
	updated := update(replacement, 2, 0)
	if updated.Work.TypeChecks != 2 {
		t.Fatalf("changed external bytes reused stale artifacts: %+v", updated.Work)
	}
	// Checkout edits require the second command even with identical metadata.
	writeDeclarationFixture(t, root, "fixture.go", strings.Replace(source, "return Lookup()", "return Lookup() + 1", 1))
	updated = update(updated, 2, 0)
	// The external bytes are identical now, while the selected Go files change.
	writeDeclarationFixture(t, root, "additional.go", "package app\nconst Additional = 0\n")
	updated = update(updated, 2, 0)
	update(updated, 1, 1)
}

func TestShareWitnessRequiresTheSameObservedRevision(t *testing.T) {
	options, err := watch.Pin(watch.Options{ShallowRoots: []string{t.TempDir()}, MaxFiles: 1, MaxBytes: 1, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	first := &externalWitness{options: options, revision: "observed"}
	engine := Engine{checkouts: map[string]*checkout{"one": {versions: map[uint64]*snapshot{1: {external: first}}}}}
	identical := &externalWitness{options: options, revision: "observed"}
	if got := engine.shareWitness(identical); got != first {
		t.Fatal("equivalent snapshot did not share its existing verification scope")
	}
	changed := &externalWitness{options: options, revision: "new observation"}
	if got := engine.shareWitness(changed); got != changed {
		t.Fatal("different revisions shared verification state")
	}
}

func TestExternalWitnessDetectsNewPackageAndEmbedInputs(t *testing.T) {
	for _, test := range []struct {
		name, addition string
		patterns       []string
	}{
		{name: "package file", addition: "additional.go"},
		{name: "embedded subtree", addition: filepath.Join("assets", "additional.txt"), patterns: []string{"assets"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, dependency := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(dependency, "assets"), 0o700); err != nil {
				t.Fatal(err)
			}
			order := []packageInput{{Dir: dependency, EmbedPatterns: test.patterns}}
			witness, _, err := externalInputs(t.Context(), root, order, 20, 1024)
			if err != nil {
				t.Fatal(err)
			}
			if current, err := witness.current(t.Context()); err != nil || !current {
				t.Fatalf("initial external snapshot: current = %t, error = %v", current, err)
			}
			if err := os.WriteFile(filepath.Join(dependency, test.addition), []byte("new input"), 0o600); err != nil {
				t.Fatal(err)
			}
			if current, err := witness.current(t.Context()); err != nil || current {
				t.Fatalf("after input addition: current = %t, error = %v", current, err)
			}
		})
	}
}
