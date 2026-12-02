package semanticindex

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestRetainedExternalInputsRoundTrip(t *testing.T) {
	reuseDigestA, reuseDigestB := sha256.Sum256([]byte("reuse-a")), sha256.Sum256([]byte("reuse-b"))
	reuseA, reuseB := [16]byte(reuseDigestA[:16]), [16]byte(reuseDigestB[:16])
	inputs := watch.Snapshot{Revision: "revision", Bytes: 27, HashedBytes: 19, HasAliases: true,
		Entries: map[string]watch.Fingerprint{
			"/module/a.go": {Digest: sha256.Sum256([]byte("a")), ReuseIdentity: reuseA, Size: 11, Mode: 0o444, Modified: time.Unix(1, 2), DirectoryIdentity: "directory-identity"},
			"/module/b.go": {Digest: sha256.Sum256([]byte("b")), ReuseIdentity: reuseB, Size: 16, Mode: 0o444, Modified: time.Unix(3, 4), HeaderBytes: 7},
		}}
	data, err := retainExternalInputs(inputs)
	if err != nil || len(data) == 0 {
		t.Fatalf("retain: bytes=%d error=%v", len(data), err)
	}
	witness := &externalWitness{revision: inputs.Revision, inputBytes: inputs.Bytes,
		inputFiles: len(inputs.Entries), inputHashedBytes: inputs.HashedBytes,
		inputAliases: inputs.HasAliases, maxFiles: len(inputs.Entries)}
	restored, err := restoreExternalInputs(data, witness)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Revision != inputs.Revision || restored.Bytes != inputs.Bytes || restored.HashedBytes != inputs.HashedBytes ||
		restored.HasAliases != inputs.HasAliases || len(restored.Entries) != len(inputs.Entries) {
		t.Fatalf("restored metadata = %+v", restored)
	}
	for path, want := range inputs.Entries {
		got := restored.Entries[path]
		if got.Digest != want.Digest || got.ReuseIdentity != want.ReuseIdentity || got.Size != want.Size || got.Mode != want.Mode || got.DirectoryIdentity != want.DirectoryIdentity ||
			!got.Modified.Equal(want.Modified) || got.HeaderBytes != want.HeaderBytes {
			t.Fatalf("restored %s = %+v, want %+v", path, got, want)
		}
	}

	data[len(data)/2] ^= 0xff
	if _, err := restoreExternalInputs(data, witness); err == nil {
		t.Fatal("corrupt retained inputs decoded successfully")
	}
}

func TestSpeculativeMapTracksOnlyOriginalExternalInputs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "dep.go")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("package a")
	options, err := watch.Pin(watch.Options{Roots: []string{root}, MaxFiles: 10, MaxBytes: 128, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	first, err := watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	w := newExternalWitness(options, first, true)
	t.Cleanup(w.close)
	held := w.observedInputs.Load()
	if held == nil || held.Entries[path].Digest != first.Entries[path].Digest {
		t.Fatal("original external file unavailable for private rebuild")
	}
	write("package b")
	if err := os.Chtimes(path, first.Entries[path].Modified, first.Entries[path].Modified); err != nil {
		t.Fatal(err)
	}
	if current, err := w.current(t.Context()); err != nil || current || w.observedInputs.Load() != nil {
		t.Fatalf("changed dependency retained as the original observation: current=%v err=%v", current, err)
	}
	fallback, err := restoreExternalInputs(w.inputs, w)
	if err != nil || fallback.Entries[path].Digest != held.Entries[path].Digest || held.Entries[path].Digest != first.Entries[path].Digest {
		t.Fatal("private rebuild lost the old immutable dependency after an external write", err)
	}
	first.HasAliases = true
	w.rememberInputs(first)
	if w.observedInputs.Load() != nil {
		t.Fatal("accepted aliased inputs for private reuse")
	}
}
