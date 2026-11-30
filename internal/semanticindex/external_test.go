package semanticindex

import (
	"os"
	"path/filepath"
	"testing"
)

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
