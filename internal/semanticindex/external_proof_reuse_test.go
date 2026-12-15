package semanticindex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// The proof after the export listing scans the external inputs again with
// the witness's options. Unchanged files keep their digests from the
// inventory, including the header digests of Go files that the package does
// not select, so the proof hashes nothing again (#233).
func TestFirstExternalProofReusesTheInventory(t *testing.T) {
	root := t.TempDir()
	dependency, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"selected.go": "package dependency\n\nfunc Selected() int { return 1 }\n"}
	// The scan keeps a reuse manifest only for a few hundred entries or more.
	for i := range 300 {
		files[fmt.Sprintf("unselected%03d.go", i)] = fmt.Sprintf("//go:build ignore\n\npackage dependency\n\nfunc Unselected%d() int { return %d }\n", i, i)
	}
	old := time.Now().Add(-time.Hour)
	for name, text := range files {
		path := filepath.Join(dependency, name)
		writeDeclarationFixture(t, dependency, name, text)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(dependency, old, old); err != nil {
		t.Fatal(err)
	}
	order := []packageInput{{ImportPath: "example.test/dependency", Dir: dependency, GoFiles: []string{"selected.go"}}}
	witness, inputs, err := externalInputs(t.Context(), func(path string) bool { return watch.Within(root, path) }, Workspace{}, order, 1000, 1<<20, true, moduleInputScope{}, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if witness == nil {
		t.Fatal("expected an external witness")
	}
	t.Cleanup(witness.close)
	if inputs.HasAliases || inputs.Entries[filepath.Join(dependency, "selected.go")].HeaderBytes != 0 ||
		inputs.Entries[filepath.Join(dependency, "unselected000.go")].HeaderBytes == 0 {
		t.Fatal("expected pinned external files with both full and header digests")
	}
	proof, err := watch.ScanReuse(t.Context(), witness.options, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if proof.Revision != witness.revision {
		t.Fatalf("unchanged inputs changed revision from %s to %s", witness.revision, proof.Revision)
	}
	t.Run("unchanged inputs reuse their digests", func(t *testing.T) {
		for _, entry := range inputs.Entries {
			if entry.Mode.IsRegular() && entry.ReuseIdentity == (watch.Fingerprint{}).ReuseIdentity {
				t.Skip("the filesystem does not expose file identities for reuse accounting")
			}
		}
		if proof.HashedBytes != 0 {
			t.Fatalf("the proof hashed %d bytes again, reused %d", proof.HashedBytes, proof.ReusedBytes)
		}
	})
	stats := Work{StageNanos: make(map[string]int64)}
	if err := verifyObservedExports(t.Context(), &stats, witness, inputs); err != nil {
		t.Fatal(err)
	}

	for _, change := range []struct {
		name, text string
	}{
		{"selected.go", "package dependency\n\nfunc Selected() int { return 3 }\n"},
		{"unselected000.go", "package dependency\n\nfunc Unselected0() int { return 0 }\n"},
	} {
		t.Run(change.name, func(t *testing.T) {
			t.Cleanup(func() {
				writeDeclarationFixture(t, dependency, change.name, files[change.name])
				if err := os.Chtimes(filepath.Join(dependency, change.name), old, old); err != nil {
					t.Fatal(err)
				}
			})
			writeDeclarationFixture(t, dependency, change.name, change.text)
			if err := verifyObservedExports(t.Context(), &stats, witness, inputs); !errors.Is(err, ErrInputsChanged) {
				t.Fatalf("proof after an edit returned %v, want ErrInputsChanged", err)
			}
		})
		if err := verifyObservedExports(t.Context(), &stats, witness, inputs); err != nil {
			t.Fatalf("proof after restoring %s: %v", change.name, err)
		}
	}
}
