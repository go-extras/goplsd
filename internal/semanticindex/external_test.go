package semanticindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestSuccessorWaitsForBothInputProofs(t *testing.T) {
	for _, externalCurrent := range []bool{true, false} {
		t.Run(fmt.Sprintf("external-current=%t", externalCurrent), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan struct{})
			checkoutDone := make(chan struct{})
			observer := watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
				close(started)
				select {
				case <-checkoutDone:
					return watch.Snapshot{Revision: fmt.Sprint(externalCurrent)}, nil
				case <-ctx.Done():
					return watch.Snapshot{}, ctx.Err()
				}
			})
			t.Cleanup(observer.Close)
			err := verifySuccessor(ctx, &externalWitness{revision: "true", observations: observer}, func(ctx context.Context) error {
				select {
				case <-started:
					close(checkoutDone)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if externalCurrent && err != nil || !externalCurrent && !errors.Is(err, ErrInputsChanged) {
				t.Fatalf("successor verification returned %v for a current external scope of %t", err, externalCurrent)
			}
		})
	}
}

func TestSuccessorCheckoutFailureCancelsIndependentExternalCheck(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	stopped := make(chan struct{})
	observer := watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return watch.Snapshot{}, ctx.Err()
	})
	t.Cleanup(observer.Close)
	failure := errors.New("changed checkout")
	err := verifySuccessor(ctx, &externalWitness{observations: observer}, func(ctx context.Context) error {
		select {
		case <-started:
			return failure
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if !errors.Is(err, failure) {
		t.Fatalf("successor verification returned %v, want %v", err, failure)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("external observation remained live after its last caller stopped")
	}
}

func TestExternalGoHeadersSkipBodiesButObserveSelectionAndLoaderErrors(t *testing.T) {
	ctx := t.Context()
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 20, 1<<20
	dep, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/app\n\ngo 1.26.11\nrequire example.test/dep v0.0.0\nreplace example.test/dep => %q\n", filepath.ToSlash(dep)))
	writeDeclarationFixture(t, root, "fixture.go", "package app\nimport \"example.test/dep\"\nfunc Lookup() int { return dep.Value() }\n")
	writeDeclarationFixture(t, dep, "go.mod", "module example.test/dep\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dep, "dep.go", "package dep\nfunc Value() int { return 1 }\n")
	const test = "package dep\n\nfunc testHelper() {\n"
	writeDeclarationFixture(t, dep, "dep_test.go", test+strings.Repeat("// test body\n", 800)+"}\n")
	const ignored = "//go:build freebsd\n\npackage dep\n\nfunc Extra() {}\n"
	writeDeclarationFixture(t, dep, "tag.go", ignored)
	inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 20, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := engine.AttachObserved(ctx, "fixture", root, nil, inputs, true, Workspace{})
	if err != nil || pub.Work.ExternalBytes-pub.Work.ExternalHashedBytes < 9000 {
		t.Fatalf("publication did not skip large test body: work=%+v error=%v", pub.Work, err)
	}
	checkCurrent := func(want bool) {
		t.Helper()
		current, err := engine.Current(ctx, pub.Checkout, pub.Generation)
		if err != nil || current != want {
			t.Fatalf("current=%t, want=%t, error=%v", current, want, err)
		}
	}
	checkCurrent(true)
	owned := engine.Ownership()
	if owned.ExternalObservations != 1 || owned.ExternalObservedHashedBytes+owned.ExternalObservedReusedBytes == 0 {
		t.Fatalf("external observation counters were not recorded: %+v", owned)
	}
	writeDeclarationFixture(t, dep, "dep_test.go", test+"// Smaller body.\n}\n")
	checkCurrent(true)
	replaceSameStat := func(name, data string) {
		t.Helper()
		path := filepath.Join(dep, name)
		info, err := os.Stat(path)
		if err != nil || info.Size() != int64(len(data)) {
			t.Fatalf("replacement must keep the same size: %s, %v", name, err)
		}
		writeDeclarationFixture(t, dep, name, data)
		restoreModTime(t, path, info.ModTime())
	}
	replaceSameStat("tag.go", strings.Replace(ignored, "freebsd", "linux  ", 1))
	checkCurrent(false)
	pub, err = engine.Reconcile(ctx, pub.Checkout, pub.Generation, watch.Snapshot{}, inputs, ExternalObservation{}, nil, func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
	// The new selected file changes the external scope, which must be
	// observed before the authoritative export listing. The uncached
	// replacement and its importer are then checked from source.
	if err != nil || pub.Work.MetadataJobs != 2 || pub.Work.TypeChecks != 2 || pub.Work.CompilerExportLoads != 0 || pub.Work.ExportsUncached == 0 {
		t.Fatalf("activated source must be loaded and analyzed: work=%+v error=%v", pub.Work, err)
	}
	checkCurrent(true)
	replaceSameStat("dep_test.go", strings.Replace(test, "package dep", "package bad", 1)+"// Smaller body.\n}\n")
	checkCurrent(false)
	if _, err := engine.Reconcile(ctx, pub.Checkout, pub.Generation, watch.Snapshot{}, inputs, ExternalObservation{}, nil, func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() }); err == nil {
		t.Fatal("malformed test package was accepted")
	}
}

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
		result, err := engine.AttachObserved(ctx, id, root, nil, observe(), false, Workspace{})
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
	inputs := observe()
	replacement, err := engine.publish(ctx, publishRequest{Checkout: "replacement", Root: root,
		inputs: inputs.Entries, inputRevision: inputs.Revision, inputAliases: inputs.HasAliases,
		inspect: func(context.Context, SnapshotLookup) { release() }}, false)
	if err != nil || replacement.Work.MetadataJobs != 1 || replacement.Work.MetadataMatches != 1 {
		t.Fatalf("replacement attach: work=%+v error=%v", replacement.Work, err)
	}
	if current, err := engine.Current(ctx, replacement.Checkout, replacement.Generation); err != nil || !current {
		t.Fatalf("handoff release closed the published witness: current=%t error=%v", current, err)
	}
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
	restoreModTime(t, name, info.ModTime())
	update := func(base Publication, wantJobs, wantMatches int) Publication {
		t.Helper()
		next, err := engine.Reconcile(ctx, base.Checkout, base.Generation, watch.Snapshot{}, observe(), ExternalObservation{}, nil, func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
		if err != nil || next.Work.MetadataJobs != wantJobs || next.Work.MetadataMatches != wantMatches {
			t.Fatalf("reconcile got work %+v and error %v", next.Work, err)
		}
		return next
	}
	updated := update(replacement, 2, 0)
	// The changed replacement is new to the build cache, so it is checked
	// from source with its importer.
	if updated.Work.TypeChecks != 2 || updated.Work.CompilerExportLoads != 0 || updated.Work.ExportsUncached == 0 {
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

func TestReconcileReusesOnlyMatchingObservedExternalInputs(t *testing.T) {
	ctx := t.Context()
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 20, 1<<20
	dep, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const source = "package app\nimport \"example.test/dep\"\nfunc Lookup() int { return dep.Value() }\n"
	const dependency = "package dep\nfunc Value() int { return 1 }\n"
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/app\n\ngo 1.26.11\nrequire example.test/dep v0.0.0\nreplace example.test/dep => %q\n", filepath.ToSlash(dep)))
	writeDeclarationFixture(t, root, "fixture.go", source)
	writeDeclarationFixture(t, dep, "go.mod", "module example.test/dep\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dep, "value.go", dependency)
	options := watch.Options{Roots: []string{root}, MaxFiles: 20, MaxBytes: 1 << 20, MaxRegistrations: 1}
	checkoutInputs := func() watch.Snapshot {
		t.Helper()
		inputs, err := watch.Scan(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	published, err := engine.AttachObserved(ctx, "app", root, nil, checkoutInputs(), true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	observe := func(publication Publication) ExternalObservation {
		t.Helper()
		current, external, err := engine.ObserveExternal(ctx, publication.Checkout, publication.Generation)
		if err != nil || !current {
			t.Fatalf("external observation: current=%t error=%v", current, err)
		}
		return external
	}
	priorExternal := observe(published)
	writeDeclarationFixture(t, root, "fixture.go", strings.Replace(source, "dep.Value()", "dep.Value() + 1", 1))
	edited := checkoutInputs()
	validate := func(ctx context.Context, _ watch.SnapshotInputProof) error {
		latest, err := watch.Scan(ctx, options)
		if err != nil {
			return err
		}
		if latest.Revision != edited.Revision {
			return ErrInputsChanged
		}
		return nil
	}
	depPath := filepath.Join(dep, "value.go")
	info, err := os.Stat(depPath)
	if err != nil {
		t.Fatal(err)
	}
	replaceDependency := func(data string) {
		t.Helper()
		writeDeclarationFixture(t, dep, "value.go", data)
		if data != dependency {
			restoreModTime(t, depPath, info.ModTime())
			return
		}
		// The original bytes with the original time are the observed file again.
		if err := os.Chtimes(depPath, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	_, err = engine.Reconcile(ctx, published.Checkout, published.Generation, watch.Snapshot{}, edited, priorExternal, func(context.Context, SnapshotLookup) {
		replaceDependency(strings.Replace(dependency, "return 1", "return 2", 1))
	}, validate)
	if !errors.Is(err, ErrInputsChanged) || engine.Ownership().ExternalReuses != 0 {
		t.Fatalf("changed dependency passed final verification: %v", err)
	}
	replaceDependency(dependency)
	updated, err := engine.Reconcile(ctx, published.Checkout, published.Generation, watch.Snapshot{}, edited, observe(published), nil, validate)
	if err != nil || updated.Work.ExternalReuses != 1 || updated.Work.MetadataJobs != 1 {
		t.Fatalf("matching external inputs: work=%+v error=%v", updated.Work, err)
	}
	unchanged, err := engine.Reconcile(ctx, updated.Checkout, updated.Generation, watch.Snapshot{}, edited, priorExternal, nil, validate)
	if err != nil || unchanged.Work.ExternalReuses != 0 {
		t.Fatalf("a predecessor's observation carried over: work=%+v error=%v", unchanged.Work, err)
	}

	observed := observe(unchanged)
	writeDeclarationFixture(t, root, "added.go", "package app\nconst Added = 1\n")
	edited = checkoutInputs()
	changedGraph, err := engine.Reconcile(ctx, unchanged.Checkout, unchanged.Generation, watch.Snapshot{}, edited, observed, nil, validate)
	if err != nil || changedGraph.Work.ExternalReuses != 0 || changedGraph.Work.MetadataJobs != 2 {
		t.Fatalf("changed graph retained observation: work=%+v error=%v", changedGraph.Work, err)
	}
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

func TestShareWitnessPreservesOwnedHandoff(t *testing.T) {
	options, err := watch.Pin(watch.Options{ShallowRoots: []string{t.TempDir()}, MaxFiles: 1, MaxBytes: 1, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	observer := watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
		return watch.Snapshot{Revision: "observed"}, nil
	})
	t.Cleanup(observer.Close)
	first := &externalWitness{options: options, revision: "observed"}
	held := &externalWitness{options: options, revision: "observed", observations: observer}
	engine := Engine{checkouts: map[string]*checkout{"one": {versions: map[uint64]*snapshot{1: {external: first}}}},
		handoffs: map[*snapshot]struct{}{{external: held}: {}}}
	if got := engine.shareWitness(held); got != first {
		t.Fatal("equivalent snapshot did not share its existing verification scope")
	}
	if current, err := held.current(t.Context()); err != nil || !current {
		t.Fatalf("dedup closed a handoff's witness: current=%t error=%v", current, err)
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
			witness, _, err := externalInputs(t.Context(), func(path string) bool { return watch.Within(root, path) }, Workspace{}, order, 20, 1024, true, moduleInputScope{}, false, nil, nil)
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
