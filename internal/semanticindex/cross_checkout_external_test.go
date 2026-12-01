package semanticindex

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestObservedAttachSharesOnlyFreshExternalWorktreeInputs(t *testing.T) {
	ctx := t.Context()
	firstRoot, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 30, 1<<20
	canonical := func() string {
		t.Helper()
		path, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	dep := canonical()
	const before = "package dep\nfunc Value() int { return 1 }\n"
	const after = "package dep\nfunc Value() any { return 1 }\n"
	writeDeclarationFixture(t, dep, "go.mod", "module example.test/dep\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dep, "value.go", before)
	const source = "package app\nimport \"example.test/dep\"\nfunc Lookup() any { return dep.Value() }\nfunc Use() any { return Lookup() }\n"
	attach := func(root, id string) Publication {
		t.Helper()
		writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/app\n\ngo 1.26.11\nrequire example.test/dep v0.0.0\nreplace example.test/dep => %q\n", filepath.ToSlash(dep)))
		writeDeclarationFixture(t, root, "fixture.go", source)
		inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 30, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		publication, err := engine.AttachObserved(ctx, id, root, nil, inputs, true)
		if err != nil {
			t.Fatal(err)
		}
		if current, err := engine.Current(ctx, id, publication.Generation); err != nil || !current {
			t.Fatalf("initial checkout proof: current=%t error=%v", current, err)
		}
		return publication
	}
	checkLine := func(pub Publication, want int) {
		t.Helper()
		result, err := engine.Lookup(ctx, Query{Checkout: pub.Checkout, Generation: pub.Generation,
			File: "fixture.go", Offset: strings.LastIndex(source, "Lookup")}, false)
		if err != nil || len(result.Locations) != 1 || result.Locations[0].StartLine != want {
			t.Fatalf("local call location: result=%+v want line=%d error=%v", result, want, err)
		}
	}
	first := attach(firstRoot, "one")
	second := attach(canonical(), "two")
	if first.Work.ExternalReuses != 0 || second.Work.ExternalReuses != 1 || second.Work.MetadataJobs != 1 || second.Work.MetadataMatches != 1 || second.Work.TypeChecks != 0 {
		t.Fatalf("second checkout did not reuse the fresh witness: first=%+v second=%+v", first.Work, second.Work)
	}
	if owned := engine.Ownership(); owned.RetainedExternalSets != 1 {
		t.Fatalf("simultaneous checkouts retained multiple inventories: %+v", owned)
	}
	checkLine(second, 2)
	if err := engine.Release(ctx, first.Checkout, first.Generation); err != nil {
		t.Fatal(err)
	}
	if current, err := engine.Current(ctx, second.Checkout, second.Generation); err != nil || !current {
		t.Fatalf("releasing the first checkout retired a live witness: current=%t error=%v", current, err)
	}

	file := filepath.Join(dep, "value.go")
	info, err := os.Stat(file)
	if err != nil || info.Size() != int64(len(after)) {
		t.Fatalf("mutation must preserve file size: %v", err)
	}
	writeDeclarationFixture(t, dep, "value.go", after)
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	third := attach(canonical(), "three")
	if third.Work.ExternalReuses != 0 || third.Work.ExternalHashedBytes == 0 || third.Work.MetadataJobs != 2 || third.Work.TypeChecks != 2 {
		t.Fatalf("changed dependency did not take the full input path: %+v", third.Work)
	}
	checkLine(third, 2)
	if current, err := engine.Current(ctx, second.Checkout, second.Generation); err != nil || current {
		t.Fatalf("old checkout accepted the same-stat dependency edit: current=%t error=%v", current, err)
	}
	if runtime.GOOS == "windows" {
		return // The deterministic Go command wrapper below uses a Unix shell.
	}

	// Mutate the dependency after the preflight but before the Go command.
	// Its size and mtime are unchanged, and the loader's selected files match.
	wrapperRoot := canonical()
	writeDeclarationFixture(t, wrapperRoot, "source", strings.Replace(after, "return 1", "return 2", 1))
	writeDeclarationFixture(t, wrapperRoot, "ready", "ready")
	wrapper := filepath.Join(wrapperRoot, "go-wrapper")
	const script = `#!/bin/sh
set -eu
if test -f "$GOPLSD_TEST_READY"; then
    rm "$GOPLSD_TEST_READY"
    cp -p "$GOPLSD_TEST_DEST" "$GOPLSD_TEST_READY"
    cat "$GOPLSD_TEST_SOURCE" > "$GOPLSD_TEST_DEST"
    touch -r "$GOPLSD_TEST_READY" "$GOPLSD_TEST_DEST"
    rm "$GOPLSD_TEST_READY"
fi
exec "$GOPLSD_TEST_GO" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	engine.environment = append(engine.environment, "GOPLSD_TEST_GO="+engine.goPath,
		"GOPLSD_TEST_READY="+filepath.Join(wrapperRoot, "ready"), "GOPLSD_TEST_SOURCE="+filepath.Join(wrapperRoot, "source"),
		"GOPLSD_TEST_DEST="+file)
	engine.goPath = wrapper
	fourth := attach(canonical(), "four")
	if fourth.Work.MetadataJobs != 2 || fourth.Work.MetadataMatches != 0 || fourth.Work.ExternalReuses != 0 || fourth.Work.ExternalHashedBytes == 0 {
		t.Fatalf("dependency change during Go discovery reused preflight evidence: %+v", fourth.Work)
	}
	checkLine(fourth, 2)
}
