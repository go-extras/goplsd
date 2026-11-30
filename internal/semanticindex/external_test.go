package semanticindex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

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
			witness, _, err := externalInputs(t.Context(), root, order, 20, 1024)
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
