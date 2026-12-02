package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestBulkAPFSProofTracksExternalEditsAndWritableMappings(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var filesystem unix.Statfs_t
	if err := unix.Statfs(root, &filesystem); err != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		t.Skip("requires an APFS fixture")
	}
	const fileCount = minimumParallelReuseEntries
	for i := range fileCount {
		write(t, filepath.Join(root, fmt.Sprintf("f%04d.go", i)), "package p\n")
	}
	selected := filepath.Join(root, "f0000.go")
	outside := filepath.Join(t.TempDir(), "outside.go")
	if err := os.Link(selected, outside); err != nil {
		t.Fatal(err)
	}
	options := Options{Roots: []string{root}, MaxFiles: fileCount + 2, MaxBytes: 1 << 20, MaxRegistrations: 1}
	previous, err := Scan(t.Context(), options)
	if err != nil || previous.reuseTree == nil || len(previous.reuseTree.roots) != 1 {
		t.Fatalf("initial scan: manifest=%t err=%v", previous.reuseTree != nil, err)
	}
	if previous.Entries[selected].ReuseIdentity == ([reuseIdentitySize]byte{}) {
		t.Skip("APFS does not expose per-file generation identities")
	}
	anchor, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := anchor.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := anchor.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	cache := reuseParentCache{manifest: previous.reuseTree, reusePath: newContentReuseDomains(), reuseFS: make(map[uint64]bool)}
	index := previous.reuseTree.roots[0]
	if !cache.validateBulkLeaf(t.Context(), anchor, info, previous.Entries, index) {
		t.Fatal("bulk parser did not reproduce the ordinary inventory proof")
	}
	if warm, err := ScanReuse(t.Context(), options, previous); err != nil || warm.Revision != previous.Revision || warm.HashedBytes != 0 {
		t.Fatalf("unchanged scan: hash bytes=%d err=%v", warm.HashedBytes, err)
	}

	// #nosec G304 -- this path is an owned fixture link to the selected source.
	file, err := os.OpenFile(outside, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	mapping, err := unix.Mmap(int(file.Fd()), 0, len("package p\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Munmap(mapping); err != nil {
			t.Error(err)
		}
	})
	if cache.validateBulkLeaf(t.Context(), anchor, info, previous.Entries, index) {
		t.Fatal("bulk proof accepted a file with a writable shared mapping")
	}
	mapping[8] = 'q'
	if err := unix.Msync(mapping, unix.MS_SYNC); err != nil {
		t.Fatal(err)
	}
	timestamp := previous.Entries[selected].Modified
	if err := os.Chtimes(outside, timestamp, timestamp); err != nil {
		t.Fatal(err)
	}
	changed, err := ScanReuse(t.Context(), options, previous)
	if err != nil || changed.Revision == previous.Revision || changed.HashedBytes == 0 {
		t.Fatalf("mapped edit with restored time: hash bytes=%d err=%v", changed.HashedBytes, err)
	}
	exact, err := Scan(t.Context(), options)
	if err != nil || exact.Revision != changed.Revision {
		t.Fatalf("reuse scan diverged from the full scan: err=%v", err)
	}
}
