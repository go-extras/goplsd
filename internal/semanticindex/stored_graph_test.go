package semanticindex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-extras/goplsd/internal/gosdk"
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
	buildDependencies(t, restartEnvironment(), root)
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
	var persister *Persister
	if store != nil {
		persister = NewPersister(store, 4)
	}
	engine, publication, err := graphAttach(t, persister, root)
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

// toolchainEnvironment names the toolchain and module cache, as a build
// profile does for the service.
var toolchainEnvironment = sync.OnceValues(func() ([]string, error) {
	output, err := exec.Command("go", "env", "-json", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		return nil, err
	}
	var paths struct{ GOROOT, GOMODCACHE string }
	if err := json.Unmarshal(output, &paths); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(paths.GOROOT) || !filepath.IsAbs(paths.GOMODCACHE) {
		return nil, fmt.Errorf("go env printed %q", output)
	}
	root, err := gosdk.Root(paths.GOROOT)
	if err != nil {
		return nil, err
	}
	return []string{"GOROOT=" + root, "GOMODCACHE=" + paths.GOMODCACHE}, nil
})

// Direct index fixtures bypass workspace resolution. Give go list the same
// physical SDK root as the service so the inventory observes its source files.
func testProfileEnvironment(t testing.TB) []string {
	t.Helper()
	toolchain, err := toolchainEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	return append(restartEnvironment(), toolchain...)
}

// graphAttach attaches root with its inventory to a new engine.
func graphAttach(t *testing.T, persister *Persister, root string) (*Engine, Publication, error) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "graph-fixture", Reuse: true, Layout: "postings", Persister: persister,
		Environment: testProfileEnvironment(t)})
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	publication, err := engine.AttachObserved(t.Context(), "graph", root, nil, inputs, true, Workspace{})
	return engine, publication, err
}

// explainGraphScope logs which path of the stored graph falls outside the
// fixture's scope, for a restart that did not use the graph.
func explainGraphScope(t *testing.T, store *memoryStore, root, dependency string) {
	t.Helper()
	toolchain, err := toolchainEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{dependency}
	for _, entry := range toolchain {
		roots = append(roots, entry[strings.Index(entry, "=")+1:])
	}
	resolved := make(physicalPaths)
	for _, scope := range append([]string{root}, roots...) {
		physical, ok := resolved.resolve(scope)
		t.Logf("scope %q resolves to %q (%v)", scope, physical, ok)
	}
	for _, key := range storedGraphKeys(store) {
		order, err := decodeStoredGraph(store.payloads[key], 0)
		if err != nil {
			t.Logf("graph %s: %v", key, err)
			continue
		}
		if withinGraphScope(root, roots, order) {
			t.Logf("graph %s lies within the fixture's scope", key)
		}
		for _, pkg := range order {
			paths := []string{pkg.Dir}
			for module := pkg.Module; module != nil; module = module.Replace {
				paths = append(paths, module.GoMod)
			}
			for _, path := range paths {
				if path == "" || withinGraphScope(root, roots, []packageInput{{Dir: path}}) {
					continue
				}
				physical, ok := resolved.resolve(path)
				t.Logf("%s: %q resolves to %q (%v), outside the scope", pkg.ImportPath, path, physical, ok)
				return
			}
		}
	}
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
	if first.StoredGraphs != 0 || first.StoredGraphMisses != 0 || first.MetadataJobs != 2 || first.ExportsDeferred != 1 ||
		saved.GraphsSaved != 1 || saved.GraphsFailed != 0 || len(keys) != 1 {
		t.Fatalf("first lifetime %+v saved %+v and the store holds graphs %v", first, saved, keys)
	}
	if len(want) != 1 || !strings.HasSuffix(want[0].File, "provider.go") {
		t.Fatalf("definition %+v", want)
	}

	restarted, saved, got := graphLifetime(t, store, root)
	if restarted.StoredGraphs != 1 || restarted.StoredGraphMisses != 0 || restarted.MetadataJobs != 1 ||
		restarted.ExportsDeferred != 0 || restarted.TypeChecks != 0 || saved.GraphsSaved != 0 {
		explainGraphScope(t, store, root, dependency)
		t.Fatalf("restart from the stored graph %+v saved %+v", restarted, saved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored definition %+v, want %+v", got, want)
	}

	// Only a signature changes outside the workspace: the files and imports
	// stay, but the replacement's export, part of the graph, does not.
	writeGraphSources(t, root, dependency, "Value(n, m int)", "Value(1, 2)")
	buildDependencies(t, restartEnvironment(), root)
	changed, saved, got := graphLifetime(t, store, root)
	if changed.StoredGraphs != 0 || changed.StoredGraphMisses != 1 || changed.MetadataJobs != 1 ||
		changed.ExportsDeferred != 0 || changed.TypeChecks == 0 || saved.GraphsSaved != 1 {
		t.Fatalf("restart after the replacement changed %+v saved %+v", changed, saved)
	}
	if _, _, fresh := graphLifetime(t, nil, root); !reflect.DeepEqual(got, fresh) {
		t.Fatalf("definition after a changed graph %+v, want %+v", got, fresh)
	}
	if again, _, _ := graphLifetime(t, store, root); again.StoredGraphs != 1 || len(storedGraphKeys(store)) != 1 {
		t.Fatalf("the replaced graph was not stored once: %+v, graphs %v", again, storedGraphKeys(store))
	}
}

// MetadataJobs counts discoveries' listings, not go commands. A first
// observed attach runs the graph listing twice, once for discovery and once
// beside it; a restart from the stored graph runs it once.
func TestFirstDiscoveryAndRestartGoCommands(t *testing.T) {
	wrapper, log := recordingGo(t)
	t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	root, _ := graphFixture(t)
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	first, _, _ := graphLifetime(t, store, root)
	graphs, stale, exports := goCommands(t, log)
	if first.MetadataJobs != 2 || first.StoredGraphs != 0 || graphs != 2 || stale != 1 || exports != 1 {
		t.Fatalf("first attach %+v ran %d graph listings, %d build cache queries, and %d export listings", first, graphs, stale, exports)
	}
	restarted, _, _ := graphLifetime(t, store, root)
	graphs, stale, exports = goCommands(t, log)
	if restarted.MetadataJobs != 1 || restarted.StoredGraphs != 1 || graphs != 1 || stale != 1 || exports != 1 {
		t.Fatalf("restart %+v ran %d graph listings, %d build cache queries, and %d export listings", restarted, graphs, stale, exports)
	}
}

func TestStoredSourceGraphKeepsItsSourceInputs(t *testing.T) {
	root, dependency := graphFixture(t)
	t.Setenv("GOCACHE", t.TempDir())
	wrapper, log := recordingGo(t)
	t.Setenv("PATH", filepath.Dir(wrapper)+string(os.PathListSeparator)+os.Getenv("PATH"))
	store := newMemoryStore()
	first, _, want := graphLifetime(t, store, root)
	if first.CompilerExportLoads != 0 || first.TypeChecks == 0 {
		t.Fatalf("the first graph was not built from source: %+v", first)
	}
	keys := storedGraphKeys(store)
	if len(keys) != 1 {
		t.Fatalf("stored graphs %v, want one", keys)
	}
	order, err := decodeStoredGraph(store.payloads[keys[0]], 0)
	if err != nil || len(order) == 0 || slices.ContainsFunc(order, func(pkg packageInput) bool {
		return pkg.Export != "" || pkg.ExportPending
	}) {
		t.Fatalf("the stored graph does not describe complete source inputs: %v", err)
	}

	// Compiler exports can appear between lifetimes. The saved source keys
	// are still valid when the fresh listing and dependency proof agree.
	buildDependencies(t, restartEnvironment(), root)
	goCommands(t, log)
	restarted, _, got := graphLifetime(t, store, root)
	graphs, stale, exports := goCommands(t, log)
	if graphs != 1 || stale != 0 || exports != 0 {
		t.Fatalf("source-only restart listed %d graphs, %d cache queries and %d exports", graphs, stale, exports)
	}
	if restarted.StoredGraphs != 1 || restarted.TypeChecks != 0 || restarted.StoreHits == 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("source-only restart %+v returned %+v, want %+v", restarted, got, want)
	}

	// A changed dependency must miss its old artifact even with the same
	// package and file list. Select the new signature against the live input.
	writeGraphSources(t, root, dependency, "Value(n, m int)", "Value(1, 2)")
	changed, _, got := graphLifetime(t, store, root)
	if changed.StoreMisses == 0 || changed.TypeChecks == 0 || len(got) != 1 || !strings.HasSuffix(got[0].File, "provider.go") {
		t.Fatalf("after the source edit work was %+v and the answer was %+v", changed, got)
	}
}

func TestDamagedStoredGraphIsListedAgain(t *testing.T) {
	root, _ := graphFixture(t)
	store := newMemoryStore()
	_, _, want := graphLifetime(t, store, root)
	key := storedGraphKeys(store)[0]
	store.payloads[key][len(store.payloads[key])/2] ^= 0x40

	work, saved, got := graphLifetime(t, store, root)
	if work.StoredGraphs != 0 || work.StoredGraphMisses != 0 || work.MetadataJobs != 2 || work.ExportsDeferred != 1 || saved.GraphsSaved != 1 {
		t.Fatalf("restart with a damaged graph %+v saved %+v", work, saved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("definition %+v, want %+v", got, want)
	}
	if again, _, _ := graphLifetime(t, store, root); again.StoredGraphs != 1 {
		t.Fatalf("the damaged graph was not replaced: %+v", again)
	}
}

func TestFailedListKeepsTheStoredGraph(t *testing.T) {
	root, _ := graphFixture(t)
	store := newMemoryStore()
	_, _, want := graphLifetime(t, store, root)
	module, err := os.ReadFile(filepath.Join(root, "go.mod")) // #nosec G304 -- the test owns the fixture directory.
	if err != nil {
		t.Fatal(err)
	}

	// The stored graph still decodes, but go list rejects the module file.
	writeDeclarationFixture(t, root, "go.mod", string(module)+"require (\n")
	persister := NewPersister(store, 4)
	if _, _, err := graphAttach(t, persister, root); err == nil {
		t.Fatal("attach with an unparsable go.mod succeeded")
	}
	if saved := closePersister(t, persister); saved.GraphsSaved != 0 || saved.GraphsFailed != 0 {
		t.Fatalf("a failed attach wrote a graph: %+v", saved)
	}

	writeDeclarationFixture(t, root, "go.mod", string(module))
	work, _, got := graphLifetime(t, store, root)
	if work.StoredGraphs != 1 || work.TypeChecks != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("restart after the failed attach %+v, definition %+v, want %+v", work, got, want)
	}
}

func TestStoredGraphOutsideTheCurrentModulesIsNotInventoried(t *testing.T) {
	root, former := graphFixture(t)
	store := newMemoryStore()
	graphLifetime(t, store, root)

	// The replacement moves. The stored graph still names the former
	// directory, which nothing in the checkout selects any more.
	current, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, current, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	writeGraphSources(t, root, current, "Value(n int)", "Value(1)")
	module, err := os.ReadFile(filepath.Join(root, "go.mod")) // #nosec G304 -- the test owns the fixture directory.
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", strings.Replace(string(module), filepath.ToSlash(former), filepath.ToSlash(current), 1))

	// A contradicted guess would count a miss; a refused one is not made.
	// Discovery establishes the replacement scope before listing exports.
	work, saved, got := graphLifetime(t, store, root)
	if work.StoredGraphs != 0 || work.StoredGraphMisses != 0 || work.MetadataJobs != 2 || saved.GraphsSaved != 1 {
		t.Fatalf("restart after the replacement moved %+v saved %+v", work, saved)
	}
	if len(got) != 1 || !watch.Within(current, strings.TrimPrefix(got[0].File, "external:")) {
		t.Fatalf("definition %+v, want one in %s", got, current)
	}
}

func TestWithinGraphScope(t *testing.T) {
	directory := func() string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	root, scope, outside := directory(), directory(), directory()
	for _, dir := range []string{filepath.Join(root, "a"), filepath.Join(scope, "p"), filepath.Join(outside, "p")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(scope, "go.mod"), filepath.Join(outside, "go.mod")} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		pkg  packageInput
		want bool
	}{
		{"checkout", packageInput{Dir: filepath.Join(root, "a")}, true},
		{"scope", packageInput{Dir: filepath.Join(scope, "p"), Module: &module{GoMod: filepath.Join(scope, "go.mod")}}, true},
		{"directory", packageInput{Dir: filepath.Join(outside, "p")}, false},
		{"missing directory", packageInput{Dir: filepath.Join(scope, "gone")}, false},
		{"no directory", packageInput{}, false},
		{"module file", packageInput{Dir: filepath.Join(root, "a"), Module: &module{GoMod: filepath.Join(outside, "go.mod")}}, false},
		{"replaced module file", packageInput{Dir: filepath.Join(scope, "p"),
			Module: &module{GoMod: filepath.Join(scope, "go.mod"), Replace: &module{GoMod: filepath.Join(outside, "go.mod")}}}, false},
	}
	// The inventory reads a link's target: an allowed spelling is not enough.
	if err := os.Symlink(filepath.Join(outside, "p"), filepath.Join(scope, "link")); err == nil {
		tests = append(tests, struct {
			name string
			pkg  packageInput
			want bool
		}{"link out of the scope", packageInput{Dir: filepath.Join(scope, "link")}, false})
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for _, test := range tests {
		order := []packageInput{{Dir: filepath.Join(root, "a")}, test.pkg}
		if got := withinGraphScope(root, []string{scope}, order); got != test.want {
			t.Errorf("%s: withinGraphScope = %v, want %v", test.name, got, test.want)
		}
	}
}

func TestDecodeStoredGraphRejectsPathsOutsideItsForm(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "provider")
	valid := func() packageInput {
		return packageInput{ImportPath: "example.test/provider", Dir: dir, GoFiles: []string{"provider.go"},
			EmbedFiles: []string{"static/data.txt"}, Export: filepath.Join(dir, "export.a"), DepOnly: true,
			Module: &module{Path: "example.test/provider", Dir: dir, GoMod: filepath.Join(dir, "go.mod")}}
	}
	encode := func(t *testing.T, order ...packageInput) []byte {
		t.Helper()
		data, err := retainMetadata(order)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if order, err := decodeStoredGraph(encode(t, valid()), 0); err != nil || len(order) != 1 || !reflect.DeepEqual(order[0], valid()) {
		t.Fatalf("valid graph decoded to %+v, %v", order, err)
	}
	// go list reports an absolute replacement as go.mod spells it, with
	// forward slashes on Windows.
	slashed := valid()
	slashed.Module.Replace = &module{Path: "example.test/provider", Dir: filepath.ToSlash(dir), GoMod: filepath.ToSlash(filepath.Join(dir, "go.mod"))}
	if order, err := decodeStoredGraph(encode(t, slashed), 0); err != nil || len(order) != 1 || !reflect.DeepEqual(order[0], slashed) {
		t.Fatalf("graph with a slashed replacement decoded to %+v, %v", order, err)
	}
	for _, test := range []struct {
		name   string
		change func(*packageInput)
	}{
		{"relative directory", func(p *packageInput) { p.Dir = "provider" }},
		{"unclean directory", func(p *packageInput) {
			p.Dir = dir + string(filepath.Separator) + ".." + string(filepath.Separator) + "provider"
		}},
		{"unclean slashed replacement", func(p *packageInput) {
			p.Module.Replace = &module{Path: "example.test/other", Dir: filepath.ToSlash(dir) + "/../provider", GoMod: filepath.ToSlash(filepath.Join(dir, "go.mod"))}
		}},
		{"file outside the directory", func(p *packageInput) { p.GoFiles = []string{".." + string(filepath.Separator) + "other.go"} }},
		{"absolute embedded file", func(p *packageInput) { p.EmbedFiles = []string{filepath.Join(dir, "data.txt")} }},
		{"relative export", func(p *packageInput) { p.Export = "export.a" }},
		{"relative module directory", func(p *packageInput) { p.Module.Dir = "provider" }},
		{"relative replacement go.mod", func(p *packageInput) {
			p.Module.Replace = &module{Path: "example.test/other", Dir: dir, GoMod: "go.mod"}
		}},
		{"unnamed package", func(p *packageInput) { p.ImportPath = "" }},
		{"incomplete package", func(p *packageInput) { p.Incomplete = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			pkg := valid()
			test.change(&pkg)
			if order, err := decodeStoredGraph(encode(t, pkg), 0); err == nil {
				t.Fatalf("decoded %+v", order)
			}
		})
	}
	t.Run("decoded graph over the go list limit", func(t *testing.T) {
		data := encode(t, valid(), valid(), valid())
		single := encode(t, valid())
		if _, err := decodeStoredGraph(data, int64(len(single))); err == nil {
			t.Fatal("decoded a graph larger than the limit")
		}
	})
	t.Run("payload over the retained limit", func(t *testing.T) {
		if _, err := decodeStoredGraph(make([]byte, maxRetainedGraph+1), 0); err == nil {
			t.Fatal("decoded an oversized payload")
		}
	})
	t.Run("empty graph", func(t *testing.T) {
		if _, err := decodeStoredGraph(encode(t), 0); err == nil {
			t.Fatal("decoded an empty graph")
		}
	})
}

// keepingStore removes no payload, as a store does for one that a published
// root names.
type keepingStore struct{ *memoryStore }

func (keepingStore) DiscardArtifact(context.Context, string) (bool, error) { return false, nil }

func TestPersisterCountsGraphsAsPendingAndFailsAKeptGraph(t *testing.T) {
	store := newMemoryStore()
	store.entered, store.release = make(chan struct{}), make(chan struct{})
	persister := NewPersister(keepingStore{store}, 4)
	persister.saveGraph("package-graph:fixture", []byte("first"))
	<-store.entered
	persister.saveGraph("package-graph:fixture", []byte("second"))
	if pending := persister.Stats().Pending; pending != 2 {
		t.Fatalf("pending %d with one graph being written and one queued", pending)
	}
	close(store.release)
	saved := closePersister(t, persister)
	if saved.Pending != 0 || saved.GraphsSaved != 1 || saved.GraphsFailed != 1 {
		t.Fatalf("stats %+v after a graph the store keeps", saved)
	}
	if got := string(store.payloads["package-graph:fixture"]); got != "first" {
		t.Fatalf("stored graph %q", got)
	}
}
