package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestFilteredBulkProofKeepsTheSelectedScopeCurrent(t *testing.T) {
	root := parallelReuseTempDir(t)
	parentPath := filepath.Join(root, "scope")
	selected := filepath.Join(parentPath, "included")
	if err := os.MkdirAll(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for index := range minimumParallelReuseEntries {
		path := filepath.Join(selected, fmt.Sprintf("file-%03d.go", index))
		write(t, path, "package fixture\n")
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	options, err := Pin(Options{
		Roots: []string{root}, FilterRoot: root, Filters: []string{"-", "+scope/included", "+scope/added"},
		MaxFiles: minimumParallelReuseEntries + 32, MaxBytes: 1 << 20, MaxRegistrations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := Scan(t.Context(), options)
	if err != nil || before.reuseTree == nil {
		t.Fatalf("initial filtered inventory: %v", err)
	}
	parent, err := safefs.OpenRoot(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	if !shallowDirectoryFilesystem(parent) {
		t.Skip("temporary directory is not on APFS")
	}
	info, err := parent.Lstat("included")
	if err != nil {
		t.Fatal(err)
	}
	s := scanner{ctx: t.Context(), options: options, previous: before.Entries, filtered: before.reuseTree,
		cutoff: time.Now().Add(-sourceModTimeCutoff), traversed: make(map[string]bool),
		result: Snapshot{Entries: make(map[string]Fingerprint)}}
	if reused, err := s.reuseFilteredSubtree(parent, "included", selected, info, nil); !reused || err != nil ||
		len(s.result.Entries) != minimumParallelReuseEntries+1 {
		t.Fatalf("stable selected subtree: reused=%v entries=%d error=%v", reused, len(s.result.Entries), err)
	}

	verify := func(previous Snapshot, changed bool) Snapshot {
		t.Helper()
		got, err := ScanIndexedCheckout(t.Context(), options, previous)
		if err != nil {
			t.Fatal(err)
		}
		full, err := Scan(t.Context(), options)
		if err != nil || got.Revision != full.Revision || (got.Revision != previous.Revision) != changed {
			t.Fatalf("checkout revision=%q full=%q previous=%q changed=%v error=%v",
				got.Revision, full.Revision, previous.Revision, changed, err)
		}
		return got
	}
	write(t, filepath.Join(parentPath, "excluded.go"), "package ignored\n")
	before = verify(before, false)
	moved := filepath.Join(parentPath, "moved")
	if err := os.Rename(selected, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(selected, os.DirFS(moved)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(selected, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	for index := range minimumParallelReuseEntries {
		path := filepath.Join(selected, fmt.Sprintf("file-%03d.go", index))
		if err := os.Chmod(path, before.Entries[path].Mode.Perm()); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	before = verify(before, true)
	if err := os.Mkdir(filepath.Join(parentPath, "added"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(parentPath, "added", "file.go"), "package added\n")
	before = verify(before, true)
	changed := filepath.Join(selected, "file-000.go")
	keepRacy(t, changed)
	before = verify(before, true)
	stamp := before.Entries[changed].Modified
	write(t, changed, "package revised\n")
	if err := os.Chtimes(changed, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	verify(before, true)
}
