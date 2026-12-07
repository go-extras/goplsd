package semanticindex

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

// graphFixture writes a workspace with an unaffected package and one that
// imports a local replacement outside the workspace.
func graphFixture(t *testing.T) (root, dependency string) {
	t.Helper()
	var err error
	if root, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if dependency, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	const path = "example.test/provider"
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire %s v0.0.0\nreplace %s => %q\n", path, path, filepath.ToSlash(dependency)))
	writeDeclarationFixture(t, root, "inner/inner.go", "package inner\n\nfunc Inner() int { return 1 }\n")
	writeDeclarationFixture(t, dependency, "go.mod", "module "+path+"\n\ngo 1.26.11\n")
	writeGraphSources(t, root, dependency, "Value(n int)", "Value(1)")
	return root, dependency
}

func writeGraphSources(t *testing.T, root, dependency, signature, call string) {
	t.Helper()
	writeDeclarationFixture(t, root, "fixture.go", "package fixture\n\nimport \"example.test/provider\"\n\nvar Used = provider."+call+"\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nimport \"strings\"\n\nfunc "+signature+" int { return len(strings.TrimSpace(\" \")) }\n")
}

// graphLifetime attaches root with its inventory to a new engine, answers
// the definition of the fixture's call, and closes the persister, as one
// daemon lifetime of the service does. A nil store runs without one.
func graphLifetime(t *testing.T, store *memoryStore, root string) (Work, PersisterStats, []Span) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	var persister *Persister
	if store != nil {
		persister = NewPersister(store, 4)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "graph-fixture", Reuse: true, Layout: "postings", Persister: persister,
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	publication, err := engine.AttachObserved(t.Context(), "graph", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(root, "fixture.go")) // #nosec G304 -- the test owns the fixture directory.
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.Lookup(t.Context(), Query{Checkout: publication.Checkout, Generation: publication.Generation,
		File: "fixture.go", Offset: strings.Index(string(source), "Value"), IncludeDeclaration: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	var saved PersisterStats
	if persister != nil {
		saved = closePersister(t, persister)
	}
	return publication.Work, saved, result.Locations
}

func storedGraphKeys(store *memoryStore) []string {
	var keys []string
	for _, key := range store.keys() {
		if strings.HasPrefix(key, "package-graph:") {
			keys = append(keys, key)
		}
	}
	return keys
}

func TestRestartInventoriesTheStoredGraphBesideGoList(t *testing.T) {
	root, dependency := graphFixture(t)
	store := newMemoryStore()
	first, saved, want := graphLifetime(t, store, root)
	keys := storedGraphKeys(store)
	if first.StoredGraphs != 0 || first.StoredGraphMisses != 0 || saved.GraphsSaved != 1 || saved.GraphsFailed != 0 || len(keys) != 1 {
		t.Fatalf("first lifetime %+v saved %+v and the store holds graphs %v", first, saved, keys)
	}
	if len(want) != 1 || !strings.HasSuffix(want[0].File, "provider.go") {
		t.Fatalf("definition %+v", want)
	}

	restarted, saved, got := graphLifetime(t, store, root)
	if restarted.StoredGraphs != 1 || restarted.StoredGraphMisses != 0 || restarted.MetadataJobs != 1 ||
		restarted.TypeChecks != 0 || saved.GraphsSaved != 0 {
		t.Fatalf("restart from the stored graph %+v saved %+v", restarted, saved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored definition %+v, want %+v", got, want)
	}

	// Only a signature changes outside the workspace: the files and imports
	// stay, but the replacement's export, part of the graph, does not.
	writeGraphSources(t, root, dependency, "Value(n, m int)", "Value(1, 2)")
	changed, saved, got := graphLifetime(t, store, root)
	if changed.StoredGraphs != 0 || changed.StoredGraphMisses != 1 || changed.TypeChecks == 0 || saved.GraphsSaved != 1 {
		t.Fatalf("restart after the replacement changed %+v saved %+v", changed, saved)
	}
	if _, _, fresh := graphLifetime(t, nil, root); !reflect.DeepEqual(got, fresh) {
		t.Fatalf("definition after a changed graph %+v, want %+v", got, fresh)
	}
	if again, _, _ := graphLifetime(t, store, root); again.StoredGraphs != 1 || len(storedGraphKeys(store)) != 1 {
		t.Fatalf("the replaced graph was not stored once: %+v, graphs %v", again, storedGraphKeys(store))
	}
}

func TestDamagedStoredGraphIsListedAgain(t *testing.T) {
	root, _ := graphFixture(t)
	store := newMemoryStore()
	_, _, want := graphLifetime(t, store, root)
	key := storedGraphKeys(store)[0]
	store.payloads[key][len(store.payloads[key])/2] ^= 0x40

	work, saved, got := graphLifetime(t, store, root)
	if work.StoredGraphs != 0 || work.StoredGraphMisses != 0 || work.MetadataJobs != 1 || saved.GraphsSaved != 1 {
		t.Fatalf("restart with a damaged graph %+v saved %+v", work, saved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("definition %+v, want %+v", got, want)
	}
	if again, _, _ := graphLifetime(t, store, root); again.StoredGraphs != 1 {
		t.Fatalf("the damaged graph was not replaced: %+v", again)
	}
}
