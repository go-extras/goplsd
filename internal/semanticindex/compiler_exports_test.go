package semanticindex

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestFirstObservedAttachListsExportsBesideDiscovery(t *testing.T) {
	root, engine := declarationTestIndex(t)
	dependency, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const path = "example.test/provider"
	const mainSource = "package fixture\nimport (\n\t\"strings\"\n\t\"" + path + "\"\n)\nvar Used = provider.Value + len(strings.TrimSpace(\" \"))\n"
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire %s v0.0.0\nreplace %s => %q\n", path, path, filepath.ToSlash(dependency)))
	writeDeclarationFixture(t, root, "fixture.go", mainSource)
	writeDeclarationFixture(t, dependency, "go.mod", "module "+path+"\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\nimport \"strings\"\nvar Value = len(strings.Repeat(\"x\", 2))\n")
	buildDependencies(t, engine.environment, root)

	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	publication, err := engine.AttachObserved(t.Context(), "deferred", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	work := publication.Work
	// The workspace package imports two dependencies, so its check takes the
	// exports listed beside the discovery, which ran without them.
	if work.ExportsDeferred != 1 || work.ExportsListed != 1 || work.MetadataJobs != 2 || work.TypeChecks != 1 || work.CompilerExportLoads != 2 {
		t.Fatalf("first observed attachment work: %+v", work)
	}
	current, err := engine.find(Query{Checkout: publication.Checkout, Generation: publication.Generation})
	if err != nil {
		t.Fatal(err)
	}
	stub := current.base[path].artifact
	if stub == nil || !stub.exportPending || stub.compilerExport != "" || stub.dependency == nil {
		t.Fatalf("dependency artifact %+v", stub)
	}
	if listed := current.exports.paths; listed[path] == "" || listed["strings"] == "" {
		t.Fatalf("snapshot keeps exports %v", listed)
	}

	// A dependency declaration is checked against the exports of its own
	// imports, and the answer matches an engine that listed them at once.
	query := Query{Checkout: publication.Checkout, Generation: publication.Generation, File: "fixture.go",
		Offset: strings.Index(mainSource, "Value"), IncludeDeclaration: true}
	got, err := engine.Lookup(t.Context(), query, false)
	if err != nil {
		t.Fatal(err)
	}
	if work := engine.Ownership(); work.CompilerExportLoads != 2 || work.ExportsDeferred != 1 || work.ExportsListed != 1 {
		t.Fatalf("dependency navigation changed build totals: %+v", work)
	}
	_, eager := declarationTestIndex(t)
	eager.maxBytes, eager.maxFiles = engine.maxBytes, engine.maxFiles
	immediate, err := eager.Attach(t.Context(), "immediate", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if immediate.Work.ExportsDeferred != 0 || immediate.Work.ExportsListed != 0 {
		t.Fatalf("attachment without an inventory deferred exports: %+v", immediate.Work)
	}
	query.Checkout, query.Generation = immediate.Checkout, immediate.Generation
	want, err := eager.Lookup(t.Context(), query, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Locations) != 1 || got.Locations[0].File == "fixture.go" || !reflect.DeepEqual(got.Locations, want.Locations) {
		t.Fatalf("dependency definition %+v, want %+v", got.Locations, want.Locations)
	}
}

func TestSameGraphIgnoresOnlyExports(t *testing.T) {
	base := []packageInput{
		{Name: "fixture", ImportPath: "example.test/fixture", Dir: "/w", GoFiles: []string{"a.go"}, Imports: []string{"strings"}},
		{Name: "strings", ImportPath: "strings", Dir: "/goroot/src/strings", DepOnly: true, GoFiles: []string{"strings.go"}, ExportPending: true},
	}
	clone := func() []packageInput {
		order := make([]packageInput, len(base))
		for i, input := range base {
			input.GoFiles = append([]string(nil), input.GoFiles...)
			order[i] = input
		}
		return order
	}
	listed := clone()
	listed[1].ExportPending, listed[1].Export = false, "/cache/strings-d"
	if !sameGraph(base, listed) {
		t.Fatal("lists that differ only in exports differ")
	}
	for name, change := range map[string]func([]packageInput){
		"files":   func(order []packageInput) { order[1].GoFiles = append(order[1].GoFiles, "extra.go") },
		"error":   func(order []packageInput) { order[1].Error = &struct{ Err string }{"broken"} },
		"package": func(order []packageInput) { order[1].Dir = "/other" },
		"length":  func(order []packageInput) {},
	} {
		changed := clone()
		change(changed)
		if name == "length" {
			changed = changed[:1]
		}
		if sameGraph(base, changed) {
			t.Fatalf("lists with different %s are the same", name)
		}
	}
}

func TestCompilerExportListTakesOneMatchingList(t *testing.T) {
	deferred := []packageInput{
		{Name: "fixture", ImportPath: "example.test/fixture", Dir: "/w", GoFiles: []string{"a.go"}},
		{Name: "strings", ImportPath: "strings", Dir: "/goroot/src/strings", DepOnly: true, ExportPending: true},
	}
	complete := []packageInput{deferred[0], deferred[1]}
	complete[1].ExportPending, complete[1].Export = false, "/cache/strings-d"
	changed := []packageInput{complete[0], complete[1]}
	changed[0].GoFiles = []string{"a.go", "b.go"}
	finished := func(order []packageInput, err error) *exportListing {
		listing := &exportListing{cancel: func() {}, done: make(chan struct{}), order: order, err: err,
			stats: Work{MetadataJobs: 1, StageNanos: map[string]int64{"metadata-load": 7}}}
		close(listing.done)
		return listing
	}
	stats := &Work{StageNanos: make(map[string]int64)}

	list := newCompilerExportList(deferred, finished(complete, nil))
	for range 2 {
		if export, err := list.path(t.Context(), stats, "strings"); err != nil || export != "/cache/strings-d" {
			t.Fatalf("export = %q, %v", export, err)
		}
	}
	if stats.ExportsListed != 1 || stats.MetadataJobs != 1 || stats.StageNanos["compiler-export-list"] != 7 {
		t.Fatalf("listing was not taken once: %+v", stats)
	}
	if got, err := list.settle(t.Context(), stats); err != nil || !reflect.DeepEqual(got, complete) {
		t.Fatalf("publication takes the complete order: %+v, %v", got, err)
	}
	if got, err := list.settle(t.Context(), stats); err != nil || got != nil {
		t.Fatalf("publication took the complete order twice: %+v, %v", got, err)
	}

	// A listing nobody needed still decides publication.
	failure := errors.New("go list failed")
	for name, listing := range map[string]*exportListing{
		"changed graph": finished(changed, nil),
		"failed list":   finished(nil, failure),
	} {
		want := ErrInputsChanged
		if listing.err != nil {
			want = failure
		}
		list := newCompilerExportList(deferred, listing)
		if _, err := list.settle(t.Context(), stats); !errors.Is(err, want) {
			t.Fatalf("%s: settle returned %v", name, err)
		}
		if _, err := list.path(t.Context(), stats, "strings"); !errors.Is(err, want) {
			t.Fatalf("%s: a later import returned %v", name, err)
		}
	}

	// A later build's order carries the exports its deferred artifacts need.
	list = newCompilerExportList(complete, nil)
	if got, err := list.settle(t.Context(), stats); err != nil || got != nil {
		t.Fatalf("an order with exports settled %+v, %v", got, err)
	}
	list.seal()
	if list.order != nil || list.paths["strings"] != "/cache/strings-d" {
		t.Fatalf("sealed exports %+v", list.paths)
	}
	if newCompilerExportList(deferred[:1], nil) != nil {
		t.Fatal("an order without exports has an export list")
	}
}

// restartFixture writes a workspace with an unaffected package and one that
// imports a local replacement outside the workspace.
func restartFixture(t *testing.T, signature, call string) (root, dependency string) {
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
	writeRestartSources(t, root, dependency, signature, call)
	writeDeclarationFixture(t, dependency, "go.mod", "module "+path+"\n\ngo 1.26.11\n")
	return root, dependency
}

func writeRestartSources(t *testing.T, root, dependency, signature, call string) {
	t.Helper()
	writeDeclarationFixture(t, root, "fixture.go", "package fixture\n\nimport \"example.test/provider\"\n\nvar Used = provider."+call+"\n")
	writeDeclarationFixture(t, dependency, "provider.go", "package provider\n\nimport \"strings\"\n\nfunc "+signature+" int { return len(strings.TrimSpace(\" \")) }\n")
}

// observedLifetime attaches root with its inventory to a new engine using
// goExe and store, as one daemon lifetime of the service does.
func observedLifetime(t *testing.T, goExe string, store *memoryStore, root string) (Publication, *Engine, error) {
	t.Helper()
	var persister *Persister
	if store != nil {
		persister = NewPersister(store, 4)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "restart-fixture", Reuse: true, Layout: "postings", Persister: persister,
		Environment: testProfileEnvironment(t)})
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	publication, err := engine.AttachObserved(t.Context(), "restart", root, nil, inputs, true, Workspace{})
	if persister != nil {
		closePersister(t, persister)
		// These fixtures exercise deferred exports with cached packages.
		// Discard the graph so the next attach takes that discovery path.
		for _, key := range storedGraphKeys(store) {
			if removed, discardErr := store.DiscardArtifact(t.Context(), key); discardErr != nil || !removed {
				t.Fatalf("discard fixture graph: removed=%t, err=%v", removed, discardErr)
			}
		}
	}
	return publication, engine, err
}

// restartEnvironment is the build environment of the restart fixtures.
func restartEnvironment() []string {
	return append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
		"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")
}

// buildDependencies fills the build cache with the compiler exports of the
// packages root imports, as a build of the checkout would. The index lists
// exports only for packages whose exports the cache holds and checks the
// others from source, so a fixture that loads exports builds first.
func buildDependencies(t *testing.T, environment []string, root string) {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- the test runs the go found on PATH with fixed arguments.
	command := exec.CommandContext(t.Context(), goExe, "list", "-e", "-deps", "-export", "-pgo=off", "-f", "{{.ImportPath}}", "./...")
	command.Dir, command.Env = root, environment
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("fill the build cache: %v\n%s", err, output)
	}
}

func lookupFixtureValue(t *testing.T, engine *Engine, publication Publication, root string) []Span {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(root, "fixture.go")) // #nosec G304 -- the test owns the fixture directory.
	if err != nil {
		t.Fatal(err)
	}
	result, err := engine.Lookup(t.Context(), Query{Checkout: publication.Checkout, Generation: publication.Generation,
		File: "fixture.go", Offset: strings.Index(string(source), "Value"), IncludeDeclaration: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	return result.Locations
}

func TestRestartChecksAgainstExportsOfAChangedReplacement(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	root, dependency := restartFixture(t, "Value(n int)", "Value(1)")
	buildDependencies(t, restartEnvironment(), root)
	store := newMemoryStore()
	if _, _, err := observedLifetime(t, goExe, store, root); err != nil {
		t.Fatal(err)
	}
	// Only the signature changes: the graph names the same files and
	// imports, so only the export of the replacement differs.
	writeRestartSources(t, root, dependency, "Value(n, m int)", "Value(1, 2)")
	buildDependencies(t, restartEnvironment(), root)

	restarted, engine, err := observedLifetime(t, goExe, store, root)
	if err != nil {
		t.Fatal(err)
	}
	work := restarted.Work
	if work.ExportsDeferred != 1 || work.ExportsListed != 1 || work.TypeChecks != 1 || work.StoreHits == 0 {
		t.Fatalf("restart after the replacement changed: %+v", work)
	}
	immediate, eager, err := observedLifetime(t, goExe, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	got, want := lookupFixtureValue(t, engine, restarted, root), lookupFixtureValue(t, eager, immediate, root)
	if len(got) != 1 || !strings.HasSuffix(got[0].File, "provider.go") || !reflect.DeepEqual(got, want) {
		t.Fatalf("definition after restart %+v, want %+v", got, want)
	}
}

func TestRestoredAttachRejectsADifferentExportList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := restartFixture(t, "Value(n int)", "Value(1)")
	buildDependencies(t, restartEnvironment(), root)
	store := newMemoryStore()
	if _, _, err := observedLifetime(t, goExe, store, root); err != nil {
		t.Fatal(err)
	}
	// This go names another package outside the workspace whenever it lists
	// exports.
	wrapper := filepath.Join(t.TempDir(), "go")
	script := fmt.Sprintf("#!/bin/sh\nfor argument in \"$@\"; do\n  if [ \"$argument\" = -export ]; then\n    %q \"$@\" | sed 's/\"Name\": \"provider\"/\"Name\": \"renamed\"/'\n    exit 0\n  fi\ndone\nexec %q \"$@\"\n", goExe, goExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test runs its own wrapper.
		t.Fatal(err)
	}
	store.lookups = 0
	stored := len(store.keys())
	// Every workspace package is restored, so no checker takes the second
	// list; publication must still compare it.
	if _, _, err := observedLifetime(t, wrapper, store, root); !errors.Is(err, ErrInputsChanged) {
		t.Fatalf("a different export list returned %v", err)
	}
	if store.lookups != stored+1 {
		t.Fatalf("restored lifetime made %d lookups, want %d payload lookups and one graph miss", store.lookups, stored)
	}
}

// goCommands counts the go list commands that a recordingGo log holds by
// kind: graph listings, build cache queries, and export listings. It then
// empties the log.
func goCommands(t *testing.T, log string) (graphs, stale, exports int) {
	t.Helper()
	data, err := os.ReadFile(log) // #nosec G304 -- the test owns the log.
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		arguments := strings.Fields(line)
		switch {
		case len(arguments) == 0 || arguments[0] != "list":
		case slices.Contains(arguments, "-export"):
			exports++
		case slices.Contains(arguments, "-json=ImportPath,Stale,EmbedFiles"):
			stale++
		default:
			graphs++
		}
	}
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return graphs, stale, exports
}

// A first observed attach lists the graph twice: once for discovery, and
// once beside it with the exports. The two must agree even when no checker
// takes the exports, here because every workspace package is restored.
func TestRestoredAttachRejectsCompetingGraphLists(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := restartFixture(t, "Value(n int)", "Value(1)")
	buildDependencies(t, restartEnvironment(), root)
	store := newMemoryStore()
	if _, _, err := observedLifetime(t, goExe, store, root); err != nil {
		t.Fatal(err)
	}
	// This go adds an embed pattern to the workspace package in the first
	// graph listing only.
	dir := t.TempDir()
	wrapper, log := filepath.Join(dir, "go"), filepath.Join(dir, "commands.log")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = list ]; then
  for argument in "$@"; do
    case "$argument" in -export|-json=ImportPath,Stale,EmbedFiles) exec %q "$@";; esac
  done
  if mkdir %q 2>/dev/null; then
    %q "$@" | sed 's/"Name": "fixture"/"Name": "fixture", "EmbedPatterns": ["different"]/'
    exit 0
  fi
fi
exec %q "$@"
`, log, goExe, filepath.Join(dir, "changed"), goExe, goExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test runs its own wrapper.
		t.Fatal(err)
	}
	store.lookups = 0
	stored := len(store.keys())
	if _, _, err := observedLifetime(t, wrapper, store, root); !errors.Is(err, ErrInputsChanged) {
		t.Fatalf("competing package graphs returned %v", err)
	}
	if graphs, stale, exports := goCommands(t, log); graphs != 2 || stale != 1 || exports != 1 {
		t.Fatalf("go ran %d graph listings, %d build cache queries, and %d export listings; want 2, 1, and 1", graphs, stale, exports)
	}
	if store.lookups != stored+1 {
		t.Fatalf("restored lifetime made %d lookups, want %d payload lookups and one graph miss", store.lookups, stored)
	}
}
