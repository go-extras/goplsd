package watch

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestDeepBulkProofExercisesStableProductionInventory(t *testing.T) {
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-3 * time.Second)
	const filesPerDirectory = bulkSubtreeWork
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
	t.Run("directory slots agree with the inventory", func(t *testing.T) {
		c := qt.New(t)
		tree := *baseline.reuseTree
		tree.nodes = slices.Clone(tree.nodes)
		entries := maps.Clone(baseline.Entries)
		check := func(want bool) {
			t.Helper()
			cutoff := time.Now().Add(-sourceModTimeCutoff)
			for _, parallel := range []bool{false, true} {
				var walk bulkDirectoryProof
				if parallel {
					walk.enableSubtreeWorkers()
				}
				c.Assert(walk.matchesDeepTree(t.Context(), directory, opened, &tree, entries,
					rootIndex, cutoff), qt.Equals, want)
			}
			clone := bulkDirectoryProof{page: make([]byte, 64<<10)}
			c.Assert(clone.cloneEquivalentTree(t.Context(), directory, opened, &tree, maps.Clone(entries),
				rootIndex, cutoff), qt.Equals, want)
		}
		check(true)
		pkg := filepath.Join(root, "package-00")
		file := filepath.Join(pkg, "file-000.go")
		for _, path := range []string{file, pkg} {
			index := slices.IndexFunc(tree.nodes, func(node reuseManifestNode) bool {
				return node.path == path
			})
			c.Assert(index, qt.Not(qt.Equals), -1)
			if entries[path].Mode.IsDir() {
				tree.nodes[index].directory = -1
			} else {
				tree.nodes[index].directory = 0
			}
			check(false)
			tree.nodes[index] = baseline.reuseTree.nodes[index]
		}
		// With the original slots restored, every walk must still descend
		// into package-00 and check the file itself.
		entry := entries[file]
		entry.Size++
		entries[file] = entry
		check(false)
	})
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
		if proof.walkDeepChild(t.Context(), int(liveParent.Fd()), baseline.reuseTree, baseline.Entries,
			index, time.Now().Add(-sourceModTimeCutoff), proof) {
			t.Fatal("accepted a parked descriptor that did not match the live child")
		}
		if !prove() {
			t.Fatal("could not observe the original directory through a fresh descriptor")
		}
	})
	checkSiblings := func(t *testing.T) {
		if proof.cursors == nil {
			t.Skip("retained checkout cursors unavailable within the descriptor limit")
		}
		for i := range 3 {
			path := filepath.Join(root, fmt.Sprintf("package-%02d", i))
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
		}
		if prove() {
			t.Fatal("a parked cursor accepted changed directory metadata")
		}
		if !prove() {
			t.Fatal("stale sibling cursors forced a second fallback on an unchanged tree")
		}
	}
	t.Run("one fallback after changes to several parked siblings", checkSiblings)
	proof.enableSubtreeWorkers()
	if proof.workers != nil {
		t.Run("one fallback with parallel child proofs", checkSiblings)
	}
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

// Exercise the nested open after a parent enumeration. A symlink to the
// very same directory would pass both identity checks if openat followed it.
func TestTransientBulkChildChecksTheParentRecord(t *testing.T) {
	root := parallelReuseTempDir(t)
	path := filepath.Join(root, "child")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Open(root) // #nosec G304 -- open a test-owned directory.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	proof := bulkDirectoryProof{page: make([]byte, 64<<10), dirDev: make([]uint32, 1), dirIno: make([]uint64, 1)}
	if !proof.verifyDeepFilesystem(parent, info) {
		t.Skip("temporary directory is not on APFS")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 {
		t.Fatal("invalid APFS directory metadata")
	}
	// #nosec G115 -- The signed device number was checked for negativity above.
	proof.dirDev[0], proof.dirIno[0] = uint32(stat.Dev), stat.Ino
	manifest := &reuseManifest{nodes: []reuseManifestNode{{path: "child", firstChild: -1}}}
	entries := map[string]Fingerprint{"child": {Mode: info.Mode()}}
	check := func(want bool, change string) {
		t.Helper()
		if got := proof.walkDeepChild(t.Context(), int(parent.Fd()), manifest, entries, 0, time.Now(), &proof); got != want {
			t.Fatalf("%s: matched=%v, want %v", change, got, want)
		}
	}
	check(true, "stable empty directory")
	proof.dirDev[0] ^= 1
	check(false, "device changed")
	proof.dirDev[0] ^= 1
	proof.dirIno[0] ^= 1
	check(false, "inode changed")
	proof.dirIno[0] ^= 1
	entries["child"] = Fingerprint{Mode: info.Mode() ^ 0o100}
	check(false, "mode changed")
	entries["child"] = Fingerprint{Mode: info.Mode()}
	write(t, filepath.Join(path, "added.go"), "package p\n")
	check(false, "added file")
	if err := os.Remove(filepath.Join(path, "added.go")); err != nil {
		t.Fatal(err)
	}
	check(true, "empty again")
	if err := os.Rename(path, path+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("child-moved", path); err != nil {
		t.Fatal(err)
	}
	check(false, "link to same inode")
}

func TestTransientBulkChildFencesAfterDescendants(t *testing.T) {
	c := qt.New(t)
	tmp := parallelReuseTempDir(t)
	root := filepath.Join(tmp, "checkout")
	nested := filepath.Join(root, "child", "grandchild")
	leaf := filepath.Join(nested, "leaf")
	c.Assert(os.MkdirAll(leaf, 0o700), qt.IsNil)
	dir, err := safefs.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Assert(dir.Close(), qt.IsNil) })
	if !shallowDirectoryFilesystem(dir) {
		t.Skip("temporary directory is not on APFS")
	}

	old := time.Now().Add(-time.Hour)
	source := filepath.Join(nested, "source.go")
	write(t, source, "package p\n")
	c.Assert(os.Chtimes(source, old, old), qt.IsNil)
	for i := range minimumParallelReuseEntries {
		path := filepath.Join(leaf, fmt.Sprintf("file-%03d.go", i))
		write(t, path, "package p\n")
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
	}
	c.Assert(os.Chtimes(nested, old, old), qt.IsNil)
	const updated = "package replacement\n"
	replacement := filepath.Join(tmp, "replacement.go")
	write(t, replacement, updated)
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	tree := first.reuseTree
	c.Assert(tree, qt.IsNotNil)
	c.Assert(tree.subtrees, qt.IsFalse)
	c.Assert(tree.roots, qt.HasLen, 1)
	marker := filepath.Join(leaf, "file-000.go")
	index := slices.IndexFunc(tree.nodes, func(node reuseManifestNode) bool { return node.path == marker })
	c.Assert(index, qt.Not(qt.Equals), -1)
	opened, err := dir.Stat(".")
	c.Assert(err, qt.IsNil)
	cutoff := time.Now().Add(-sourceModTimeCutoff)
	var proof bulkDirectoryProof
	c.Assert(proof.matchesDeepTree(t.Context(), dir, opened, tree, first.Entries, tree.roots[0], cutoff), qt.IsTrue)

	// With no workers or parked cursors, seeing the marker means the
	// transient walk has finished listing grandchild and is inside leaf.
	// Replace source.go now and leave only grandchild's ctime changed.
	clear(proof.seen)
	replaced := false
	ctx := &hookContext{Context: t.Context(), remaining: 1}
	ctx.hook = func() {
		if !proof.deepSeen(index) {
			ctx.remaining = 1
			return
		}
		c.Assert(os.Rename(replacement, source), qt.IsNil)
		c.Assert(os.Chtimes(nested, old, old), qt.IsNil)
		replaced = true
	}
	matched := proof.matchesDeepTree(ctx, dir, opened, tree, first.Entries, tree.roots[0], cutoff)
	c.Assert(replaced, qt.IsTrue)
	c.Assert(matched, qt.IsFalse)
	current, err := ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(current.Revision, qt.Not(qt.Equals), first.Revision)
	c.Assert(current.Entries[source].Digest, qt.Equals, sha256.Sum256([]byte(updated)))
}
