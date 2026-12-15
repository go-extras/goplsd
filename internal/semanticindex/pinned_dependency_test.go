package semanticindex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

// A restored workspace package needs no checker, so no import completes the
// pending stub of a dependency that the build cache no longer holds. The
// build completes it anyway, and a pinned context keeps it after the
// dependency changes on disk.
func TestRestoredWorkspaceKeepsUncachedDependencyPinned(t *testing.T) {
	wrapper, _ := coldGo(t)
	root, dependency := t.TempDir(), t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nfunc Value() int { return 1 }\n")
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire example.test/provider v0.0.0\nreplace example.test/provider => %q\n", dependency))
	const source = "package fixture\n\nimport \"example.test/provider\"\n\nfunc Read() int { return provider.Value() }\nvar Used = Read()\n"
	writeDeclarationFixture(t, root, "fixture.go", source)
	command := exec.CommandContext(t.Context(), wrapper, "list", "-export", "-pgo=off", "example.test/provider") // #nosec G204 -- the test runs its own wrapper.
	command.Dir, command.Env = root, restartEnvironment()
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("warm compiler cache: %v\n%s", err, output)
	}
	store := newMemoryStore()
	first, _, err := observedLifetime(t, wrapper, store, root)
	if err != nil {
		t.Fatal(err)
	}
	if first.Work.CompilerExportLoads != 1 || first.Work.TypeChecks != 1 || len(store.keys()) != 1 {
		t.Fatalf("warm attach: loads=%d checks=%d store=%v", first.Work.CompilerExportLoads, first.Work.TypeChecks, store.keys())
	}
	if err := os.RemoveAll(filepath.Join(filepath.Dir(wrapper), "cache")); err != nil {
		t.Fatal(err)
	}

	// observedLifetime discards the graph but keeps the workspace payload.
	before, engine, err := observedLifetime(t, wrapper, store, root)
	if err != nil {
		t.Fatal(err)
	}
	engine.persister = nil // The fixture helper has joined and closed its writer.
	if before.Work.StoreHits != 1 || before.Work.ExportsUncached != 1 || before.Work.CompilerExportLoads != 0 {
		t.Fatalf("cold attach: hits=%d uncached=%d loads=%d", before.Work.StoreHits, before.Work.ExportsUncached, before.Work.CompilerExportLoads)
	}
	snapshot, err := engine.find(Query{Checkout: before.Checkout, Generation: before.Generation})
	if err != nil {
		t.Fatal(err)
	}
	pkg := snapshot.base["example.test/provider"].artifact
	if pkg == nil || pkg.exportPending || len(pkg.exports) == 0 {
		t.Fatalf("the cold attach published provider %+v", pkg)
	}
	scan := func() watch.Snapshot {
		t.Helper()
		value, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	previous := scan()
	if previous.Revision != snapshot.inputRevision || len(snapshot.metadata) == 0 {
		t.Fatal("could not exercise the retained-graph reconciliation path")
	}

	// A body edit in the checkout must continue to use the provider pinned by
	// the current context, even when the provider on disk is no longer valid.
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nfunc Value() string { return \"changed after attach\" }\n")
	edited := strings.Replace(source, "return provider.Value()", "return 1 + provider.Value()", 1)
	writeDeclarationFixture(t, root, "fixture.go", edited)
	later, err := engine.Reconcile(t.Context(), before.Checkout, before.Generation, previous, scan(), SpeculativeExternalObservation(), nil, func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
	if err != nil {
		t.Fatalf("pinned reconcile: %v", err)
	}
	if later.Work.MetadataReuses != 1 {
		t.Fatalf("local edit did not use retained metadata: %+v", later.Work)
	}
	query := Query{Checkout: later.Checkout, Generation: later.Generation, File: "fixture.go", Offset: strings.LastIndex(edited, "Read"), IncludeDeclaration: true}
	result, err := engine.Lookup(t.Context(), query, true)
	if err != nil || len(result.Locations) != 2 {
		t.Fatalf("pinned references: %+v, %v", result, err)
	}
}

// A dependency checked from source that only source can export keeps its
// verified bytes, so a pinned context checks importers against them after
// the files change on disk.
func TestSourceOnlyUncachedDependencyStaysPinned(t *testing.T) {
	wrapper, _ := coldGo(t)
	root, dependency := t.TempDir(), t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dependency, "child/child.go", "package child\n\nvar Value interface{ seal() }\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nimport \"example.test/provider/child\"\n\nvar Value = child.Value\n")
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire example.test/provider v0.0.0\nreplace example.test/provider => %q\n", dependency))
	const source = "package fixture\n\nimport \"example.test/provider\"\n\nfunc Read() any { return provider.Value }\nvar Used = Read()\n"
	writeDeclarationFixture(t, root, "fixture.go", source)
	before, engine, err := observedLifetime(t, wrapper, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	if before.Work.ExportsUncached != 2 || before.Work.CompilerExportLoads != 0 || before.Work.TypeChecks != 3 {
		t.Fatalf("cold attach: uncached=%d loads=%d checks=%d", before.Work.ExportsUncached, before.Work.CompilerExportLoads, before.Work.TypeChecks)
	}
	snapshot, err := engine.find(Query{Checkout: before.Checkout, Generation: before.Generation})
	if err != nil {
		t.Fatal(err)
	}
	pkg := snapshot.base["example.test/provider"].artifact
	if pkg.exportPending || !pkg.sourceExports || len(pkg.exports) != 0 {
		t.Fatalf("failed to exercise the checked source-only result: pending=%t source=%t exports=%d", pkg.exportPending, pkg.sourceExports, len(pkg.exports))
	}
	scan := func() watch.Snapshot {
		t.Helper()
		value, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	previous := scan()
	if previous.Revision != snapshot.inputRevision || len(snapshot.metadata) == 0 {
		t.Fatal("could not exercise the retained-graph reconciliation path")
	}

	// A body edit in the checkout must continue to use the provider pinned by
	// the current context, even when the provider on disk is no longer valid.
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nfunc Value() string { return \"changed after attach\" }\n")
	edited := strings.Replace(source, "return provider.Value", "if false { return nil }; return provider.Value", 1)
	writeDeclarationFixture(t, root, "fixture.go", edited)
	later, err := engine.Reconcile(t.Context(), before.Checkout, before.Generation, previous, scan(), SpeculativeExternalObservation(), nil, func(ctx context.Context, _ watch.SnapshotInputProof) error { return ctx.Err() })
	if err != nil {
		t.Fatalf("pinned reconcile: %v", err)
	}
	if later.Work.MetadataReuses != 1 {
		t.Fatalf("local edit did not use retained metadata: %+v", later.Work)
	}
	query := Query{Checkout: later.Checkout, Generation: later.Generation, File: "fixture.go", Offset: strings.LastIndex(edited, "Read"), IncludeDeclaration: true}
	result, err := engine.Lookup(t.Context(), query, true)
	if err != nil || len(result.Locations) != 2 {
		t.Fatalf("pinned references: %+v, %v", result, err)
	}
}

// A build that replaces a reused stub leaves older snapshots their own
// binding, and the engine keeps reusing the replacement under the shared
// key whatever order a release rebuilds its map in.
func TestUpgradeKeepsHistoricalStubAndRetainsCheckedArtifact(t *testing.T) {
	wrapper, _ := coldGo(t)
	dependency := t.TempDir()
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nfunc Value() int { return 1 }\n")
	pinnedRoot := func(module string) (string, string, watch.Snapshot) {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/%s\n\ngo 1.26.11\nrequire example.test/provider v0.0.0\nreplace example.test/provider => %q\n", module, dependency))
		const source = "package fixture\n\nimport \"example.test/provider\"\n\nfunc Read() int { return provider.Value() }\nvar Used = Read()\n"
		writeDeclarationFixture(t, root, "fixture.go", source)
		inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
		if err != nil {
			t.Fatal(err)
		}
		return root, source, inputs
	}
	oldRoot, oldSource, oldInputs := pinnedRoot("older")
	newRoot, _, newInputs := pinnedRoot("newer")
	cmd := exec.CommandContext(t.Context(), wrapper, "list", "-export", "-pgo=off", "example.test/provider") // #nosec G204 -- the test runs its own wrapper.
	cmd.Dir, cmd.Env = oldRoot, restartEnvironment()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("warm compiler cache: %v\n%s", err, output)
	}
	engine := New(Config{GoExecutable: wrapper, BuildKey: "split-fixture", Reuse: true, Layout: "postings", Environment: restartEnvironment()})
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	anchor := writeListingModule(t, map[string]string{"a.go": "package anchor\nfunc A() {}\n"})
	if _, err := engine.Attach(t.Context(), "anchor", anchor, nil); err != nil {
		t.Fatal(err)
	}
	before, err := engine.AttachObserved(t.Context(), "old", oldRoot, nil, oldInputs, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	get := func(pub Publication) *artifact {
		t.Helper()
		old, err := engine.find(Query{Checkout: pub.Checkout, Generation: pub.Generation})
		if err != nil {
			t.Fatal(err)
		}
		return old.delta["example.test/provider"].artifact
	}
	old := get(before)
	if old == nil || !old.exportPending || len(old.exports) != 0 {
		t.Fatalf("baseline did not retain a compiler stub: %+v", old)
	}
	if err := os.RemoveAll(filepath.Join(filepath.Dir(wrapper), "cache")); err != nil {
		t.Fatal(err)
	}

	query := Query{Checkout: before.Checkout, Generation: before.Generation, File: "fixture.go",
		Offset: strings.LastIndex(oldSource, "Read"), IncludeDeclaration: true, Historical: true}
	type publicationResult struct {
		value Publication
		err   error
	}
	built := make(chan publicationResult, 1)
	go func() {
		value, err := engine.AttachObserved(t.Context(), "new", newRoot, nil, newInputs, true, Workspace{})
		built <- publicationResult{value, err}
	}()
	var newest Publication
	for newest.Generation == 0 {
		result, err := engine.Lookup(t.Context(), query, true)
		if err != nil || len(result.Locations) != 2 || !old.exportPending || len(old.exports) != 0 {
			t.Fatalf("old snapshot changed during the new attach: %+v, %v, stub=%t", result.Locations, err, old.exportPending)
		}
		select {
		case got := <-built:
			if got.err != nil {
				t.Fatal(got.err)
			}
			newest = got.value
		default:
		}
	}
	now := get(newest)
	if now == nil || now == old || now.exportPending || len(now.exports) == 0 || now.key != old.key || newest.Work.Hits == 0 {
		t.Fatalf("reused stub upgrade: old=%p new=%p hits=%d", old, now, newest.Work.Hits)
	}
	if get(before) != old || !old.exportPending {
		t.Fatal("the previously published binding changed")
	}

	// Releasing an independent checkout reconstructs the reuse map. Old and
	// new snapshots both still own artifacts, under exactly the same key.
	for attempt := range 20 {
		aux, err := engine.Attach(t.Context(), "aux", anchor, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Release(t.Context(), aux.Checkout, aux.Generation); err != nil {
			t.Fatal(err)
		}
		if got := engine.artifacts[now.key]; got != now {
			t.Fatalf("release %d selected older stub=%t for a live checked artifact", attempt, got == old)
		}
	}
}

// A stored graph that still marks a dependency pending is listed again and
// replaced; the packages still restore without a check.
func TestPersistedPendingGraphIsReplacedBeforeReuse(t *testing.T) {
	root, _ := graphFixture(t)
	store := newMemoryStore()
	first, _, baseline := graphLifetime(t, store, root)
	keys := storedGraphKeys(store)
	if first.TypeChecks != 2 || len(keys) != 1 {
		t.Fatalf("warm baseline changed: checks=%d graphs=%d", first.TypeChecks, len(keys))
	}
	key := keys[0]
	packagePayloads := len(store.keys()) - 1
	order, err := decodeStoredGraph(store.payloads[key], 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i, input := range order {
		if input.ImportPath == "example.test/provider" {
			if input.Export == "" || input.ExportPending {
				t.Fatal("baseline did not persist the settled compiler path")
			}
			order[i].Export, order[i].ExportPending, found = "", true, true
		}
	}
	if !found {
		t.Fatal("stored graph had no provider")
	}
	store.payloads[key], err = retainMetadata(order)
	if err != nil {
		t.Fatal(err)
	}

	restart, saved, got := graphLifetime(t, store, root)
	if restart.StoredGraphs != 0 || restart.StoredGraphMisses != 1 || restart.StoreHits != packagePayloads ||
		restart.TypeChecks != 0 || saved.GraphsSaved != 1 || !reflect.DeepEqual(got, baseline) {
		t.Fatalf("pending shape: graphs=%d misses=%d artifact hits=%d checks=%d graphs saved=%d definition=%+v",
			restart.StoredGraphs, restart.StoredGraphMisses, restart.StoreHits, restart.TypeChecks, saved.GraphsSaved, got)
	}
	again, _, final := graphLifetime(t, store, root)
	if again.StoredGraphs != 1 || again.TypeChecks != 0 || !reflect.DeepEqual(final, baseline) {
		t.Fatalf("repaired graph: hits=%d checks=%d definition=%+v", again.StoredGraphs, again.TypeChecks, final)
	}
}

// Completing a restored pending dependency reuses the version its build
// keyed, so its source counts against the input budget once.
func TestRestoringPendingExternalInputChargesItsSizeOnce(t *testing.T) {
	wrapper, _ := coldGo(t)
	root, dependency := t.TempDir(), t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	const padding = 500 << 10
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\n//"+strings.Repeat("x", padding)+"\nfunc Value() int { return 1 }\n")
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire example.test/provider v0.0.0\nreplace example.test/provider => %q\n", dependency))
	writeDeclarationFixture(t, root, "fixture.go", "package fixture\n\nimport \"example.test/provider\"\n\nvar Used = provider.Value()\n")
	store := newMemoryStore()
	first, _, err := observedLifetime(t, wrapper, store, root)
	if err != nil {
		t.Fatal(err)
	}
	if first.Work.TypeChecks != 2 || len(store.keys()) != 2 {
		t.Fatalf("cold first attach: type checks=%d store payloads=%d", first.Work.TypeChecks, len(store.keys()))
	}
	// The package payloads fit the build budget, but a second charge for the
	// same external input would exceed it. The fixture removed the graph.
	const budget = 750 << 10
	persister := NewPersister(store, 4)
	defer closePersister(t, persister)
	engine := New(Config{GoExecutable: wrapper, BuildKey: "restart-fixture", Reuse: true, Layout: "postings", Persister: persister, Environment: restartEnvironment()})
	engine.maxBytes, engine.maxFiles = budget, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	restart, err := engine.AttachObserved(t.Context(), "restart", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatalf("%d-byte outside source should fit the %d-byte attach budget: %v", padding, budget, err)
	}
	if restart.Work.StoreHits != 2 || restart.Work.TypeChecks != 0 || restart.Work.ExportsUncached != 1 {
		t.Fatalf("cache restart: hits=%d, checks=%d, uncached=%d", restart.Work.StoreHits, restart.Work.TypeChecks, restart.Work.ExportsUncached)
	}
}
