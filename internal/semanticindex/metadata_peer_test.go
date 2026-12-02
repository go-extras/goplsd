package semanticindex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestPeerMetadataAttachVerifiesNewCheckoutAndExternalScope(t *testing.T) {
	root, engine := declarationTestIndex(t)
	engine.maxFiles, engine.maxBytes = 500, 4<<20
	ctx := t.Context()
	dependency := filepath.Join(root, "dependency")
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/dep\n\ngo 1.26.11\n")
	const oldDep = "package dep\nfunc Value() int { return 1 }\n"
	writeDeclarationFixture(t, dependency, "value.go", oldDep)
	module := fmt.Sprintf("module example.test/app\n\ngo 1.26.11\nrequire example.test/dep v0.0.0\nreplace example.test/dep => %q\n", dependency)
	const function = "func Lookup() int { return dep.Value() }\nfunc Use() int { return Lookup() }\n"
	attach := func(id string, extraLocalPackage bool, wantJobs int) Publication {
		t.Helper()
		checkout := filepath.Join(root, id)
		writeDeclarationFixture(t, checkout, "go.mod", module)
		source := "package app\nimport \"example.test/dep\"\n" + function
		if id != "first" {
			source = "package app\nimport \"example.test/dep\"\n\n// Own declaration position.\n" + function
		}
		writeDeclarationFixture(t, checkout, "fixture.go", source)
		if extraLocalPackage {
			writeDeclarationFixture(t, checkout, "other/other.go", "package other\nconst Value = 1\n")
		}
		inputs, err := watch.Scan(ctx, watch.Options{
			Roots: []string{checkout}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		publication, err := engine.AttachObserved(ctx, id, checkout, nil, inputs, true)
		if err != nil || publication.Work.MetadataJobs != wantJobs {
			t.Fatalf("attach %s: metadata jobs=%d, want=%d, error=%v", id, publication.Work.MetadataJobs, wantJobs, err)
		}
		if current, err := engine.Current(ctx, id, publication.Generation); err != nil || !current {
			t.Fatalf("recheck %s: current=%t error=%v", id, current, err)
		}
		query := Query{Checkout: id, Generation: publication.Generation,
			File: "fixture.go", Offset: strings.LastIndex(source, "Lookup")}
		result, err := engine.Lookup(ctx, query, false)
		line := strings.Count(source[:strings.Index(source, "func Lookup")], "\n")
		if err != nil || len(result.Locations) != 1 || result.Locations[0].StartLine != line {
			t.Fatalf("definition in %s: result=%+v error=%v", id, result, err)
		}
		return publication
	}
	first := attach("first", false, 2)
	peer := attach("peer", false, 1)
	if peer.Work.MetadataMatches != 1 || peer.Work.ExternalReuses != 1 {
		t.Fatalf("expected a peer input and metadata match: %+v", peer.Work)
	}
	attach("different-graph", true, 2)

	path := filepath.Join(dependency, "value.go")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, dependency, "value.go", strings.Replace(oldDep, "return 1", "return 2", 1))
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	attach("after-external-save", true, 2)
	if current, err := engine.Current(ctx, "first", first.Generation); err != nil || current {
		t.Fatalf("old external input still current: %t, %v", current, err)
	}
}
