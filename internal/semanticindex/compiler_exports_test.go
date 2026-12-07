package semanticindex

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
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
	listed := current.exports.listed()
	if listed[path] == "" || listed["strings"] == "" {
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
	finished := func(order []packageInput, err error) *exportListing {
		listing := &exportListing{cancel: func() {}, done: make(chan struct{}), order: order, err: err,
			stats: Work{MetadataJobs: 1, StageNanos: map[string]int64{"metadata-load": 7}}}
		close(listing.done)
		return listing
	}
	lists := 0
	relist := func(order []packageInput) func(context.Context, *Work) ([]packageInput, error) {
		return func(context.Context, *Work) ([]packageInput, error) { lists++; return order, nil }
	}
	stats := &Work{StageNanos: make(map[string]int64)}

	list := &compilerExportList{order: deferred, listing: finished(complete, nil), list: relist(complete)}
	for range 2 {
		if export, err := list.path(t.Context(), stats, "strings"); err != nil || export != "/cache/strings-d" {
			t.Fatalf("export = %q, %v", export, err)
		}
	}
	if lists != 0 || stats.ExportsListed != 1 || stats.MetadataJobs != 1 || stats.StageNanos["compiler-export-list"] != 7 {
		t.Fatalf("listing was not taken once: lists=%d stats=%+v", lists, stats)
	}
	if got := list.settle(t.Context(), stats); !reflect.DeepEqual(got, complete) || list.settle(t.Context(), stats) != nil {
		t.Fatalf("publication takes the complete order once, got %+v", got)
	}

	// A list naming other files is a changed checkout, whichever list ran.
	changed := []packageInput{complete[0], complete[1]}
	changed[0].GoFiles = []string{"a.go", "b.go"}
	for name, list := range map[string]*compilerExportList{
		"listing": {order: deferred, listing: finished(changed, nil), list: relist(complete)},
		"relist":  {order: deferred, list: relist(changed)},
	} {
		if _, err := list.path(t.Context(), stats, "strings"); !errors.Is(err, ErrInputsChanged) {
			t.Fatalf("%s: changed graph returned %v", name, err)
		}
		if list.settle(t.Context(), stats) != nil {
			t.Fatalf("%s: a changed graph was retained", name)
		}
	}

	// A failed listing is left for the next caller, which lists again.
	failure := errors.New("go list failed")
	list = &compilerExportList{order: deferred, listing: finished(nil, failure), list: relist(complete)}
	if list.settle(t.Context(), stats) != nil || list.listed() != nil {
		t.Fatal("a failed listing was retained")
	}
	lists = 0
	if export, err := list.path(t.Context(), stats, "strings"); err != nil || export != "/cache/strings-d" || lists != 1 {
		t.Fatalf("relist after a failed listing = %q, %v after %d lists", export, err, lists)
	}
}
