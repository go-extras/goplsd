//go:build darwin

package watch

import (
	"crypto/sha256"
	"fmt"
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
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	entries := map[string]Fingerprint{path: {
		Digest: sha256.Sum256([]byte("package source\n")), Size: info.Size(), Mode: info.Mode(), Modified: info.ModTime(),
	}}
	manifest := &reuseManifest{nodes: []reuseManifestNode{{path: path, directory: -1}}}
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
	physical := func(path string) string {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	from, to := physical(t.TempDir()), physical(t.TempDir())
	old := time.Now().Add(-time.Hour)
	for _, rootPath := range []string{from, to} {
		for index := range 256 {
			name := fmt.Sprintf("file-%03d.go", index)
			path := filepath.Join(rootPath, name)
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	base, err := Scan(t.Context(), Options{Roots: []string{from}, MaxFiles: 1024, MaxBytes: 1024, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	options := Options{Roots: []string{to}, MaxFiles: 1024, MaxBytes: 1024, MaxRegistrations: 1}
	if _, supported, err := scanEquivalentNative(t.Context(), options, base, from, to, nil); err != nil || !supported {
		t.Fatalf("valid equivalent snapshot: supported=%t error=%v", supported, err)
	}
	options.MaxFiles = len(base.Entries) - 1
	if _, supported, err := scanEquivalentNative(t.Context(), options, base, from, to, nil); err != nil || supported {
		t.Fatalf("file limit: supported=%t error=%v", supported, err)
	}
	options.MaxFiles, options.MaxBytes = 1024, base.Bytes-1
	if _, supported, err := scanEquivalentNative(t.Context(), options, base, from, to, nil); err != nil || supported {
		t.Fatalf("byte limit: supported=%t error=%v", supported, err)
	}
}
