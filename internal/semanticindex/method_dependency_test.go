package semanticindex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const dependencyMethodProvider = `package provider

type Source struct{ n int }

func (s *Source) Read() int    { return s.n }
func (s *Source) Close() error { return nil }

type Reader interface{ Read() int }

type Box[T any] struct{ V T }

func (b *Box[T]) Read() T { return b.V }
`

const dependencyMethodUses = `package fixture

import "example.test/provider"

type Reader interface{ Read() int }

type Other interface {
	Read() int
	Reset()
}

type Mine struct{}

func (Mine) Read() int { return 0 }

func Use(reader Reader, other Other, mine Mine, source *provider.Source, external provider.Reader, box *provider.Box[int]) {
	reader.Read()
	other.Read()
	mine.Read()
	source.Read()
	external.Read()
	box.Read()
	source.Close()
}
`

// attachDependencyMethods returns the snapshot of a module that calls the
// methods of a dependency without facts, and the directory of the latter.
func attachDependencyMethods(t *testing.T) (*Engine, *snapshot, string) {
	t.Helper()
	root, engine := declarationTestIndex(t)
	dependency, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\n\n"+
		"require example.test/provider v0.0.0\n\nreplace example.test/provider => %q\n", filepath.ToSlash(dependency)))
	writeDeclarationFixture(t, root, "fixture.go", dependencyMethodUses)
	writeDeclarationFixture(t, dependency, "go.mod", "module example.test/provider\n\ngo 1.26.11\n")
	writeDeclarationFixture(t, dependency, "provider.go", dependencyMethodProvider)
	buildDependencies(t, engine.environment, root)
	current := attachDependencyFixture(t, engine, root)
	if payload := current.base["example.test/provider"].artifact; payload == nil || payload.facts != nil || payload.dependency == nil {
		t.Fatal("expected a dependency without facts")
	}
	return engine, current, dependency
}

func dependencyMethodQuery(current *snapshot, anchor string) Query {
	return Query{Checkout: current.checkout, Generation: current.number, File: "fixture.go",
		Offset: strings.Index(dependencyMethodUses, "\t"+anchor) + 1 + strings.Index(anchor, ".") + 1}
}

// A query on a method of a dependency finds the uses through the workspace
// types that correspond. TestIndexedMCPDifferentialDependencyMethod compares
// such queries with the pinned gopls.
func TestMethodReferencesStartInADependency(t *testing.T) {
	engine, current, _ := attachDependencyMethods(t)
	for _, test := range []struct {
		anchor string
		want   []string
	}{
		{"source.Read()", []string{"reader.Read()", "source.Read()"}},
		// A type of the dependency is no candidate, so source.Read is not a
		// reference although Source implements the interface.
		{"external.Read()", []string{"external.Read()", "mine.Read()", "other.Read()", "reader.Read()"}},
		{"source.Close()", []string{"source.Close()"}},
		// gopls cannot name the method of an instance in another package.
		{"box.Read()", nil},
	} {
		t.Run(test.anchor, func(t *testing.T) {
			result, err := engine.Lookup(t.Context(), dependencyMethodQuery(current, test.anchor), true)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(dependencyMethodUses, "\n")
			var got []string
			for _, location := range result.Locations {
				got = append(got, strings.TrimSpace(lines[location.StartLine]))
			}
			slices.Sort(got)
			if !slices.Equal(got, test.want) {
				t.Errorf("references = %q, want %q", got, test.want)
			}
		})
	}
}

// Without the verified source of the dependency the index cannot tell which
// workspace methods correspond, so it refuses the query.
func TestMethodReferencesRefuseAnUnavailableDependency(t *testing.T) {
	engine, current, dependency := attachDependencyMethods(t)
	if err := os.Remove(filepath.Join(dependency, "provider.go")); err != nil {
		t.Fatal(err)
	}
	if result, err := engine.Lookup(t.Context(), dependencyMethodQuery(current, "source.Read()"), true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("references = %+v, %v", result, err)
	}
}

// A cache entry without method facts still answers definitions. A method
// query checks the package again.
func TestDependencyMemoDropsLargeMethodFacts(t *testing.T) {
	engine, current, _ := attachDependencyMethods(t)
	navigator := current.dependencyNavigation
	key := current.base["example.test/provider"].artifact.key
	query := dependencyMethodQuery(current, "source.Read()")
	if _, err := engine.Lookup(t.Context(), query, false); err != nil {
		t.Fatal(err)
	}
	memo, ok := navigator.cached(key)
	if !ok || len(memo.methods) == 0 {
		t.Fatalf("cached = %v with %d method facts", ok, len(memo.methods))
	}
	navigator.mu.Lock()
	navigator.evictOldest()
	navigator.mu.Unlock()
	memo.methods["padding"] = methodFact{descriptor: &methodDescriptor{id: strings.Repeat("x", maxDependencyMemoBytes)}, receiver: &receiverMethodSet{}}
	navigator.cache(key, memo)
	if memo, ok = navigator.cached(key); !ok || memo.methods != nil || len(memo.declarations) == 0 {
		t.Fatalf("cached = %v with %d declarations and method facts %v", ok, len(memo.declarations), memo.methods)
	}
	result, err := engine.Lookup(t.Context(), query, true)
	if err != nil || len(result.Locations) != 2 {
		t.Fatalf("references = %+v, %v", result, err)
	}
}

func TestMethodSymbol(t *testing.T) {
	for symbol, want := range map[string]bool{
		"bytes\x00object\x00Buffer.M3":     true,
		"io\x00object\x00Reader.UM0":       true,
		"net/http\x00object\x00Server.UF0": false,
		"bytes\x00package\x00M3":           false,
		"bytes\x00object\x00M3":            false,
		"bytes\x00local\x00a.M3":           false,
	} {
		if got := methodSymbol(symbol); got != want {
			t.Errorf("methodSymbol(%q) = %v", symbol, got)
		}
	}
}
