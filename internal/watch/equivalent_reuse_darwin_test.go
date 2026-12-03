//go:build darwin

package watch

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateEquivalentContentRejectsTransformedBytes(t *testing.T) {
	rootPath := t.TempDir()
	path := filepath.Join(rootPath, "source.go")
	target := []byte("package target\n")
	if err := os.WriteFile(path, target, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	entries := map[string]Fingerprint{path: {
		Digest: sha256.Sum256([]byte("package source\n")), Size: info.Size(), Mode: info.Mode(), Modified: info.ModTime(),
	}}
	manifest := &reuseManifest{nodes: []reuseManifestNode{{path: path}}}
	if validateEquivalentContent(t.Context(), root, rootPath, manifest, entries) {
		t.Fatal("different same-size working-tree bytes were accepted")
	}
	entry := entries[path]
	entry.Digest = sha256.Sum256(target)
	entries[path] = entry
	if !validateEquivalentContent(t.Context(), root, rootPath, manifest, entries) {
		t.Fatal("matching working-tree bytes were rejected")
	}
}

func TestEquivalentNativeAppliesTargetLimitsBeforeManifest(t *testing.T) {
	root := t.TempDir()
	base := Snapshot{Entries: map[string]Fingerprint{
		filepath.Join(root, "a"): {},
		filepath.Join(root, "b"): {},
	}, Bytes: 2}
	options := Options{Roots: []string{root}, MaxFiles: 1, MaxBytes: 8, MaxRegistrations: 1}
	if _, supported, err := scanEquivalentNative(t.Context(), options, base, root, root, nil); err != nil || supported {
		t.Fatalf("file limit: supported=%t error=%v", supported, err)
	}
	options.MaxFiles, options.MaxBytes = 8, 1
	if _, supported, err := scanEquivalentNative(t.Context(), options, base, root, root, nil); err != nil || supported {
		t.Fatalf("byte limit: supported=%t error=%v", supported, err)
	}
}
