package semanticindex

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestStoredGraphDigestsRejectDamagedEvidence(t *testing.T) {
	graph := []byte{1, 2, 3}
	file := filepath.Join(t.TempDir(), "dependency.go")
	if err := os.WriteFile(file, []byte("package dependency\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := watch.Scan(t.Context(), watch.Options{Files: []string{file}, MaxFiles: 10, MaxBytes: 1000, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := retainExternalInputs(input)
	if err != nil {
		t.Fatal(err)
	}
	mount := sha256.Sum256([]byte("one mount scope"))
	witness := &externalWitness{restartScope: mount, inputs: compressed, inputFiles: len(input.Entries)}
	combined := recordStoredGraphDigests(graph, witness)
	restored, seed := splitStoredGraphDigests(combined)
	entries := seed.restore(10).Entries
	if !bytes.Equal(restored, graph) || seed.scope != mount || seed.files != 1 || entries[file].Digest != input.Entries[file].Digest {
		t.Fatalf("damaged round trip: graph %x; seed %+v; entries %+v", restored, seed, entries)
	}
	if len(seed.restore(0).Entries) != 0 {
		t.Fatal("restored a seed beyond the file limit")
	}
	for _, index := range []int{len(storedExternalDigestsPrefix), storedExternalDigestsHeader - 1, storedExternalDigestsHeader, len(combined) - sha256.Size - 1} {
		damaged := bytes.Clone(combined)
		damaged[index] ^= 1
		if data, entry := splitStoredGraphDigests(damaged); data != nil || len(entry.data) != 0 {
			t.Fatalf("corruption at byte %d kept %x or a usable seed", index, data)
		}
	}
	if data, entry := splitStoredGraphDigests(graph); !bytes.Equal(data, graph) || len(entry.data) != 0 {
		t.Fatalf("an earlier record decoded as %x or acquired a seed", data)
	}
}
