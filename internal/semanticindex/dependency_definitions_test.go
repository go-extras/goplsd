package semanticindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func attachDependencyFixture(t testing.TB, engine *Engine, root string) *snapshot {
	t.Helper()
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{
		Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	publication, err := engine.AttachObserved(t.Context(), "dep-fixture", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Release(context.Background(), publication.Checkout, publication.Generation); err != nil {
			t.Error(err)
		}
	})
	current, err := engine.find(Query{Checkout: publication.Checkout, Generation: publication.Generation})
	if err != nil {
		t.Fatal(err)
	}
	return current
}

func TestDependencyDefinitionRefusesUnavailablePinnedSource(t *testing.T) {
	for _, condition := range []string{"changed bytes", "deleted file", "input budget"} {
		t.Run(condition, func(t *testing.T) {
			root, engine := declarationTestIndex(t)
			dependency, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const path = "example.test/provider"
			const mainSource = "package fixture\nimport \"" + path + "\"\nvar Used = provider.Value\n"
			const provider = "package provider\nvar Value = 1\n"
			writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire %s v0.0.0\nreplace %s => %q\n", path, path, filepath.ToSlash(dependency)))
			writeDeclarationFixture(t, root, "fixture.go", mainSource)
			writeDeclarationFixture(t, dependency, "go.mod", "module "+path+"\n\ngo 1.26.11\n")
			writeDeclarationFixture(t, dependency, "provider.go", provider)
			buildDependencies(t, engine.environment, root)
			snapshot := attachDependencyFixture(t, engine, root)
			payload := snapshot.base[path].artifact
			if payload == nil || payload.compilerExport == "" && !payload.exportPending || payload.dependency == nil {
				t.Fatal("expected compiler exports with an unloaded dependency declaration memo")
			}
			navigator := snapshot.dependencyNavigation
			if _, cached := navigator.cached(payload.key); cached {
				t.Fatal("dependency declaration was loaded at attachment")
			}
			snapshot.dependencyNavigation.coldSlot <- struct{}{}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, _, err = snapshot.dependencyDefinition(ctx, path+"\x00package\x00Value")
			<-snapshot.dependencyNavigation.coldSlot
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled dependency lookup returned %v", err)
			}
			sourcePath := filepath.Join(dependency, "provider.go")
			switch condition {
			case "input budget":
				navigator.maxBytes = 1
			case "deleted file":
				if err := os.Remove(sourcePath); err != nil {
					t.Fatal(err)
				}
			case "changed bytes":
				info, err := os.Stat(sourcePath)
				if err != nil {
					t.Fatal(err)
				}
				writeDeclarationFixture(t, dependency, "provider.go", strings.Replace(provider, "= 1", "= 2", 1))
				if err := os.Chtimes(sourcePath, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			query := Query{Checkout: snapshot.checkout, Generation: snapshot.number, File: "fixture.go", Offset: strings.Index(mainSource, "Value")}
			before := engine.Ownership().ExternalObservations
			if _, err := engine.Lookup(t.Context(), query, false); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("dependency declaration at changed source returned %v", err)
			}
			refs, err := engine.Lookup(t.Context(), query, true)
			if err != nil || len(refs.Locations) != 1 || refs.Locations[0].File != "fixture.go" {
				t.Fatalf("workspace-only references = %+v, %v", refs, err)
			}
			if after := engine.Ownership().ExternalObservations; after != before {
				t.Fatalf("dependency declaration triggered external inventory work: %d -> %d", before, after)
			}
			memo, cached := navigator.cached(payload.key)
			if cached != (condition == "input budget") || len(memo.declarations) != 0 {
				t.Fatalf("unexpected dependency declaration memo: cached=%v declarations=%d", cached, len(memo.declarations))
			}
			if cached {
				navigator.maxBytes = engine.maxBytes
				if _, err := engine.Lookup(t.Context(), query, false); !errors.Is(err, ErrUnsupported) {
					t.Fatalf("stable refusal repeated the cold check: %v", err)
				}
			}
		})
	}
}

func TestDependencyDefinitionMemoBounds(t *testing.T) {
	navigator := &dependencyNavigator{}
	for index := range maxDependencyMemoEntries + 1 {
		navigator.cache(fmt.Sprint(index), dependencyMemo{declarations: map[string]Span{"Value": {File: "value.go"}}})
	}
	if _, ok := navigator.cached("0"); ok {
		t.Fatal("oldest declaration memo was retained")
	}
	if entries, spans, bytes := navigator.ownership(); entries != maxDependencyMemoEntries || spans != entries || bytes > maxDependencyMemoBytes {
		t.Fatalf("unexpected declaration cache ownership: %d entries, %d spans, %d bytes", entries, spans, bytes)
	}
	large := map[string]Span{strings.Repeat("x", maxDependencyMemoBytes): {File: "value.go"}}
	navigator.cache("large", dependencyMemo{declarations: large})
	if _, ok := navigator.cached("large"); ok {
		t.Fatal("oversized declaration memo was retained")
	}
}

func BenchmarkIndexedDependencyDeclaration(b *testing.B) {
	root, engine := declarationTestIndex(b)
	const text = "package fixture\nimport \"net/http\"\nvar _ = http.NewRequest\n"
	writeDeclarationFixture(b, root, "go.mod", "module example.test/dependencyfixture\n\ngo 1.26.11\n")
	writeDeclarationFixture(b, root, "fixture.go", text)
	snapshot := attachDependencyFixture(b, engine, root)
	query := Query{Checkout: snapshot.checkout, Generation: snapshot.number,
		File: "fixture.go", Offset: strings.Index(text, "NewRequest")}
	var packages, files, proofBytes int
	for _, pkg := range snapshot.base {
		if source := pkg.artifact.dependency; source != nil {
			packages++
			proofBytes += len(source.dir)
			for _, file := range source.files {
				files++
				proofBytes += len(file.name) + len(file.digest) + 8
			}
		}
	}
	navigator := snapshot.dependencyNavigation
	for _, cold := range []bool{true, false} {
		b.Run(map[bool]string{true: "cold", false: "warm"}[cold], func(b *testing.B) {
			if _, err := engine.Lookup(b.Context(), query, false); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					navigator.mu.Lock()
					navigator.evictOldest()
					navigator.mu.Unlock()
				}
				result, err := engine.Lookup(b.Context(), query, false)
				if err != nil || len(result.Locations) != 1 || result.DependencyDeclaration == "" {
					b.Fatalf("dependency definition = %+v, %v", result, err)
				}
			}
			b.ReportMetric(float64(packages), "dependency-packages")
			b.ReportMetric(float64(files), "dependency-files")
			b.ReportMetric(float64(proofBytes), "proof-payload-B")
			_, spans, bytes := navigator.ownership()
			b.ReportMetric(float64(spans), "cached-declarations")
			b.ReportMetric(float64(bytes), "declaration-cache-charge-B")
		})
	}
}
