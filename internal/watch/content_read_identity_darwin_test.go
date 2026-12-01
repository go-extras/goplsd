//go:build darwin

package watch

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func TestContentReadDoesNotAdoptGenerationFromLaterWrite(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "go")
	if err := os.WriteFile(path, []byte("old-sdk"), 0o700); err != nil {
		t.Fatal(err)
	}
	opts := Options{Files: []string{path}, MaxFiles: 1, MaxBytes: 1024, MaxRegistrations: 1}
	inputs, err := Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	entry := inputs.Entries[path]
	if entry.Digest != sha256.Sum256([]byte("old-sdk")) {
		t.Fatalf("unexpected old hash %x", entry.Digest)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	s := scanner{reusePath: newContentReuseDomains()}
	readIdentity, ok := s.contentReuseIdentity(path, before)
	if !ok {
		t.Skip("the local filesystem does not supply a content generation")
	}
	if err := os.WriteFile(path, []byte("new-sdk"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("mutation did not preserve the checked stat values: %v", err)
	}
	if generation, ok := s.contentReuseIdentity(path, after); !ok || generation == readIdentity {
		t.Fatalf("expected a different qualifying identity after the mutation")
	}
	entry.ReuseIdentity = s.contentReadIdentity(path, readIdentity, before)
	inputs.Entries[path] = entry
	if entry.ReuseIdentity != ([reuseIdentitySize]byte{}) {
		t.Fatal("a completed read acquired evidence from the later write")
	}
	fresh, err := ScanReuse(t.Context(), opts, inputs)
	if err != nil || fresh.HashedBytes != int64(len("new-sdk")) || fresh.Entries[path].Digest != sha256.Sum256([]byte("new-sdk")) {
		t.Fatalf("the next inventory did not read the new content: %v", err)
	}
}
