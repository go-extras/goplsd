package semanticindex

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// chainFiles is a chain of packages whose exported APIs name types from the
// package before them, so each export embeds its import's declarations.
var chainFiles = map[string]string{
	"go.mod": "module example.test/chain\n\ngo 1.26.11\n",
	"a/a.go": "package a\n\nimport \"strings\"\n\ntype T struct {\n\tB strings.Builder\n\tN int\n}\n\nfunc New() *T { return &T{N: 1} }\n",
	"b/b.go": "package b\n\nimport \"example.test/chain/a\"\n\ntype W struct{ *a.T }\n\nfunc F() a.T { return *a.New() }\n\nfunc G(t *a.T) W { return W{t} }\n",
	"c/c.go": "package c\n\nimport \"example.test/chain/b\"\n\nvar V = b.F()\n\nfunc H() b.W { return b.G(nil) }\n",
	"d/d.go": "package d\n\nimport \"example.test/chain/c\"\n\nvar X = c.H()\n",
}

func writeChain(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		writeChainFile(t, dir, name, text)
	}
	return dir
}

func writeChainFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// chainLifetime attaches dir to a new engine, answers where each package's
// use of the previous one is declared, and closes the persister. A nil store
// runs without one.
func chainLifetime(t *testing.T, store ArtifactStore, dir string) (Work, map[string]string, [][]Span) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var persister *Persister
	if store != nil {
		persister = NewPersister(store, 4)
	}
	engine := persistEngine(t, persister)
	published, err := engine.Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var answers [][]Span
	for _, query := range []struct{ file, symbol string }{{"b/b.go", "a.New"}, {"c/c.go", "b.G"}, {"d/d.go", "c.H"}} {
		source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(query.file))) // #nosec G304 -- the test owns the fixture directory.
		if err != nil {
			t.Fatal(err)
		}
		offset := strings.Index(string(source), query.symbol) + strings.Index(query.symbol, ".") + 1
		result, err := engine.Lookup(ctx, Query{Checkout: "chain", Generation: published.Generation,
			File: query.file, Offset: offset, IncludeDeclaration: true}, true)
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, result.Locations)
	}
	keys := make(map[string]string)
	engine.mu.RLock()
	for path, pkg := range engine.base {
		if pkg.artifact != nil && pkg.artifact.compilerExport == "" {
			keys[path] = pkg.artifact.key
		}
	}
	engine.mu.RUnlock()
	if persister != nil {
		closePersister(t, persister)
	}
	return published.Work, keys, answers
}

func TestRestoreWithoutOnePayloadChecksOnlyItsPackage(t *testing.T) {
	dir := writeChain(t, chainFiles)
	store := newMemoryStore()
	_, keys, want := chainLifetime(t, store, dir)
	for path, key := range keys {
		if _, stored := store.payloads[key]; !stored || !strings.HasPrefix(path, "example.test/chain/") {
			continue
		}
		t.Run(path, func(t *testing.T) {
			partial := newMemoryStore()
			maps.Copy(partial.payloads, store.payloads)
			delete(partial.payloads, key)
			// The package is checked against restored imports, which keep only
			// line positions; its importers must still find their payloads.
			work, restored, got := chainLifetime(t, partial, dir)
			if work.TypeChecks != 1 || work.StoreHits != len(store.payloads)-1 || !maps.Equal(restored, keys) {
				t.Fatalf("restore without %s: %+v, keys changed %v", path, work, !maps.Equal(restored, keys))
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("answers without %s:\n got %+v\nwant %+v", path, got, want)
			}
		})
	}
}

func TestLineShiftInAnImportKeepsItsImporters(t *testing.T) {
	dir := writeChain(t, chainFiles)
	store := newMemoryStore()
	chainLifetime(t, store, dir)
	// Every declaration in a moves down a line; its API does not change.
	writeChainFile(t, dir, "a/a.go", "package a\n\n// A comment moves every later declaration.\n"+strings.TrimPrefix(chainFiles["a/a.go"], "package a\n"))
	work, _, got := chainLifetime(t, store, dir)
	if work.TypeChecks != 1 || work.StoreHits != len(store.payloads)-2 {
		t.Fatalf("restart after a line shift in a: %+v; the store holds %d payloads", work, len(store.payloads))
	}
	if _, _, want := chainLifetime(t, nil, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after the shift:\n got %+v\nwant %+v", got, want)
	}

	// An API change still reaches every importer that sees it.
	writeChainFile(t, dir, "a/a.go", strings.Replace(chainFiles["a/a.go"], "N int", "N int64", 1))
	work, _, got = chainLifetime(t, store, dir)
	if work.TypeChecks < 3 {
		t.Fatalf("restart after an API change in a checked %d packages", work.TypeChecks)
	}
	if _, _, want := chainLifetime(t, nil, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after the API change:\n got %+v\nwant %+v", got, want)
	}
}
