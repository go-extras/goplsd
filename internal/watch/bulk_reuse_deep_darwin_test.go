package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestDeepBulkProofExercisesStableProductionInventory(t *testing.T) {
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-3 * time.Second)
	const filesPerDirectory = 16
	for index := range minimumParallelReuseEntries / filesPerDirectory {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("package-%02d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for index := range minimumParallelReuseEntries {
		path := filepath.Join(root, fmt.Sprintf("package-%02d", index/filesPerDirectory), fmt.Sprintf("file-%03d.go", index))
		write(t, path, "package fixture\n")
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 32,
		MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := Scan(t.Context(), options)
	if err != nil || baseline.reuseTree == nil {
		t.Fatalf("initial inventory: %v", err)
	}
	rootIndex := -1
	for index, node := range baseline.reuseTree.nodes {
		if node.path == root {
			rootIndex = index
			break
		}
	}
	if rootIndex < 0 || !new(bulkDirectoryProof).canMatchDeep(baseline.reuseTree, rootIndex) {
		t.Fatal("stable APFS root is not eligible for the deep bulk proof")
	}
	directory, err := safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if !shallowDirectoryFilesystem(directory) {
		if err := directory.Close(); err != nil {
			t.Fatal(err)
		}
		t.Skip("temporary directory is not on APFS")
	}
	opened, err := directory.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	proof := new(bulkDirectoryProof)
	proof.setDirectoryCursors(newCheckoutDirectoryCursors())
	t.Cleanup(proof.cursors.clear)
	prove := func() bool {
		return proof.matchesDeepTree(t.Context(), directory, opened, baseline.reuseTree, baseline.Entries,
			rootIndex, time.Now().Add(-sourceModTimeCutoff))
	}
	for range 2 {
		if !prove() {
			t.Fatal("deep bulk proof rejected a stable APFS inventory")
		}
	}
	t.Run("parked cursor verifies the live child name", func(t *testing.T) {
		if proof.cursors == nil {
			t.Skip("retained checkout cursors unavailable within the descriptor limit")
		}
		const name = "package-00"
		path := filepath.Join(root, name)
		index := -1
		for i, node := range baseline.reuseTree.nodes {
			if node.path == path {
				index = i
				break
			}
		}
		if index < 0 {
			t.Fatal("missing child directory in snapshot")
		}
		// Keep the parked vnode and the bulk record unchanged while the
		// anchored child name resolves to a different directory.
		otherRoot := t.TempDir()
		if err := os.Mkdir(filepath.Join(otherRoot, name), 0o700); err != nil {
			t.Fatal(err)
		}
		liveParent, err := os.Open(otherRoot) // #nosec G304 -- open a test-owned directory.
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := liveParent.Close(); err != nil {
				t.Error(err)
			}
		})
		clear(proof.seen)
		if proof.walkDeepChild(t.Context(), liveParent, baseline.reuseTree, baseline.Entries,
			index, time.Now().Add(-sourceModTimeCutoff), proof) {
			t.Fatal("accepted a parked descriptor that did not match the live child")
		}
		if !prove() {
			t.Fatal("could not observe the original directory through a fresh descriptor")
		}
	})
	t.Run("parked cursor checks changes since it was opened", func(t *testing.T) {
		if proof.cursors == nil {
			t.Skip("retained checkout cursors unavailable within the descriptor limit")
		}
		path := filepath.Join(root, "package-00")
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		transient := filepath.Join(path, "transient")
		write(t, transient, "transient")
		if err := os.Remove(transient); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
		if prove() {
			t.Fatal("a parked cursor accepted changed directory metadata")
		}
		if !prove() {
			t.Fatal("a freshly opened cursor rejected the original directory contents")
		}
	})
	if closeErr := directory.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	current, err := ScanReuse(t.Context(), options, baseline)
	if err != nil || current.Revision != baseline.Revision || current.HashedBytes != 0 {
		t.Fatalf("stable production reuse: revision=%q hashed=%d error=%v", current.Revision, current.HashedBytes, err)
	}

	changed := filepath.Join(root, "package-00", "file-000.go")
	write(t, changed, "package changed_longer\n")
	if err := os.Chtimes(changed, old, old); err != nil {
		t.Fatal(err)
	}
	directory, err = safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	opened, err = directory.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	matched := new(bulkDirectoryProof).matchesDeepTree(t.Context(), directory, opened, baseline.reuseTree,
		baseline.Entries, rootIndex, time.Now().Add(-sourceModTimeCutoff))
	if closeErr := directory.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if matched {
		t.Fatal("deep bulk tree proof accepted a stable size change")
	}
	after, err := ScanReuse(t.Context(), options, current)
	if err != nil || after.Revision == current.Revision {
		t.Fatalf("stable size change was not observed: revision=%q error=%v", after.Revision, err)
	}

	t.Run("child binding changes after the bulk walk", func(t *testing.T) {
		testDeepBulkChildBinding(t, root, baseline)
	})
}

func testDeepBulkChildBinding(t *testing.T, root string, snapshot Snapshot) {
	t.Helper()
	const name = "package-01"
	path := filepath.Join(root, name)
	index := -1
	for candidate, node := range snapshot.reuseTree.nodes {
		if node.path == path {
			index = candidate
			break
		}
	}
	if index < 0 {
		t.Fatal("missing child directory in snapshot")
	}
	parent, err := safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	cache := reuseParentCache{manifest: snapshot.reuseTree}
	stream, opened := cache.bulk.openVerifiedDeepChild(t.Context(), parent, name, snapshot.Entries[path].Mode,
		snapshot.reuseTree, snapshot.Entries, index, time.Now().Add(-sourceModTimeCutoff))
	if stream == nil {
		t.Fatal("stable child directory failed the bulk proof")
	}
	t.Cleanup(func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	})
	if !cache.validateChildBinding(parent, name, opened) {
		t.Fatal("stable child directory failed the name check")
	}
	moved := filepath.Join(root, "moved-package")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(moved), path); err != nil {
		t.Fatal(err)
	}
	if cache.validateChildBinding(parent, name, opened) {
		t.Fatal("accepted a symlink to the already verified directory")
	}
	cache.bulk = bulkDirectoryProof{}
	if cache.validateNode(t.Context(), parent, snapshot.Entries, index) {
		t.Fatal("reused a manifest directory replaced by a symlink")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(path, os.DirFS(moved)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, opened.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, opened.ModTime(), opened.ModTime()); err != nil {
		t.Fatal(err)
	}
	copied, err := parent.Lstat(name)
	if err != nil || !cache.validateDirectoryFence(opened, copied) || os.SameFile(opened, copied) {
		t.Fatalf("replacement does not have the same directory metadata and a distinct identity: %v", err)
	}
	if cache.validateChildBinding(parent, name, opened) {
		t.Fatal("accepted a different inode with the verified directory's metadata")
	}
}
