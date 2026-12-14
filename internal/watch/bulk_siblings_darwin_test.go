package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestBulkSiblingDirectories(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	dir, err := safefs.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	apfs := shallowDirectoryFilesystem(dir)
	c.Assert(dir.Close(), qt.IsNil)
	if !apfs {
		t.Skip("temporary directory is not on APFS")
	}
	const siblings = 8
	old := time.Now().Add(-time.Hour)
	for i := range 2 * siblings {
		child := filepath.Join(root, fmt.Sprintf("parent-%d", i/siblings), fmt.Sprintf("pkg-%02d", i%siblings))
		c.Assert(os.MkdirAll(child, 0o700), qt.IsNil)
		for j := range minimumParallelReuseEntries / (2 * siblings) {
			file := filepath.Join(child, fmt.Sprintf("f-%02d.go", j))
			write(t, file, "package p\n")
			c.Assert(os.Chtimes(file, old, old), qt.IsNil)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	tree := first.reuseTree
	c.Assert(tree, qt.IsNotNil)
	partition, _ := manifestFrontier(tree, maximumParallelReuseWorkers*4)
	c.Assert(partition, qt.HasLen, 2*siblings)
	cache := reuseParentCache{options: options, manifest: tree, opened: make(map[string]*os.Root)}
	defer cache.close()
	// Both parents have the same child names and file metadata. The
	// descriptor of the first parent can never validate the second.
	c.Assert(cache.validateNext(t.Context(), first.Entries, partition[siblings-3:]), qt.Equals, 3)
	partition = partition[siblings:]
	match := func() int {
		n, _ := cache.matchSiblings(t.Context(), first.Entries, partition)
		return n
	}
	c.Assert(match(), qt.Equals, siblings)
	c.Assert(match(), qt.Equals, siblings)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	c.Assert(cache.validateNext(canceled, first.Entries, partition), qt.Equals, 0)
	stable, err := ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(stable.Revision, qt.Equals, first.Revision)
	c.Assert(stable.reuseTree, qt.Equals, tree)

	// The fourth subtree needs an individual hash. An unchanged young
	// file consumes that sibling too, so the next group starts at five.
	child := filepath.Join(root, "parent-1", "pkg-03")
	file := filepath.Join(child, "f-02.go")
	keepRacy(t, file)
	young, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	cache.manifest = young.reuseTree
	c.Assert(cache.validateNext(t.Context(), young.Entries, partition), qt.Equals, 4)
	c.Assert(cache.validateNext(t.Context(), young.Entries, partition[4:]), qt.Equals, siblings-4)
	write(t, file, "package q\n")
	c.Assert(os.Chtimes(file, old, young.Entries[file].Modified), qt.IsNil)
	n, missed := cache.matchSiblings(t.Context(), young.Entries, partition)
	c.Assert(n, qt.Equals, 3)
	c.Assert(missed, qt.IsTrue)
	c.Assert(cache.validateNext(t.Context(), young.Entries, partition), qt.Equals, 0)
	cache.manifest = tree
	changed, err := ScanReuse(t.Context(), options, young)
	c.Assert(err, qt.IsNil)
	c.Assert(changed.Revision, qt.Not(qt.Equals), young.Revision)
	c.Assert(changed.Entries[file].Digest, qt.Not(qt.Equals), young.Entries[file].Digest)

	write(t, file, "package p\n")
	c.Assert(os.Chtimes(file, old, old), qt.IsNil)
	c.Assert(match(), qt.Equals, siblings)
	moved := filepath.Join(root, "moved")
	c.Assert(os.Rename(child, moved), qt.IsNil)
	c.Assert(os.Symlink("moved", child), qt.IsNil)
	c.Assert(match(), qt.Equals, 3)
	c.Assert(os.Remove(child), qt.IsNil)
	c.Assert(os.Rename(moved, child), qt.IsNil)
	c.Assert(match(), qt.Equals, siblings)

	// A mode change leaves every entry inside the directory untouched.
	// Check the failed sibling individually in this step, before returning
	// a prefix that would start another group at the same directory.
	original := first.Entries[child].Mode.Perm()
	readOnly := original &^ 0o200
	c.Assert(os.Chmod(child, readOnly), qt.IsNil)
	prefix := match()
	consumed := cache.validateNext(t.Context(), first.Entries, partition)
	reobserved, err := ScanReuse(t.Context(), options, first)
	c.Assert(os.Chmod(child, original), qt.IsNil)
	c.Assert(err, qt.IsNil)
	c.Assert(reobserved.Entries[child].Mode.Perm(), qt.Equals, readOnly)
	c.Assert(prefix, qt.Equals, 3)
	c.Assert(consumed, qt.Equals, 0)
	c.Assert(match(), qt.Equals, siblings)

	// A manifest that records subtree identities needs the ordinary verifier.
	subtrees := *tree
	subtrees.subtrees = true
	cache.manifest = &subtrees
	c.Assert(match(), qt.Equals, 0)
	cache.manifest = tree

	parent, ok := cache.parent(partition[3])
	c.Assert(ok, qt.IsTrue)
	stream, err := parent.Open(".")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Assert(stream.Close(), qt.IsNil) })
	checkChild := func(ctx context.Context) bool {
		clear(cache.bulk.seen)
		return cache.matchSibling(ctx, int(stream.Fd()), first.Entries, partition[3])
	}
	c.Assert(checkChild(t.Context()), qt.IsTrue)
	cache.bulk.device ^= 1
	c.Assert(checkChild(t.Context()), qt.IsFalse)
	cache.bulk.device ^= 1

	// Move the directory after Openat, at the first check in readDeep.
	// The open descriptor still leads to the expected files.
	var renameErr error
	duringWalk := &hookContext{Context: t.Context(), remaining: 1, hook: func() {
		renameErr = os.Rename(child, moved)
	}}
	c.Assert(checkChild(duringWalk), qt.IsFalse)
	c.Assert(renameErr, qt.IsNil)
	c.Assert(os.Rename(moved, child), qt.IsNil)
	c.Assert(checkChild(t.Context()), qt.IsTrue)

	write(t, filepath.Join(child, "new.go"), "package p\n")
	c.Assert(match(), qt.Equals, 3)
	changed, err = ScanReuse(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(changed.Revision, qt.Not(qt.Equals), first.Revision)
}
