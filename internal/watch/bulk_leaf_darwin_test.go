package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestBulkLeafOpensStreamsWithinPinnedParent(t *testing.T) {
	t.Run("two files", func(t *testing.T) { testBulkLeafStreams(t, 2) })
	t.Run("five files", func(t *testing.T) { testBulkLeafStreams(t, bulkMinFiles) })
}

func testBulkLeafStreams(t *testing.T, files int) {
	t.Helper()
	c := qt.New(t)
	outer := parallelReuseTempDir(t)
	root := filepath.Join(outer, "inputs")
	leaf := filepath.Join(root, "leaf")
	c.Assert(os.MkdirAll(leaf, 0o700), qt.IsNil)
	for n := range minimumParallelReuseEntries {
		write(t, filepath.Join(root, fmt.Sprintf("filler-%03d.go", n)), "package a\n")
	}
	for n := range files {
		write(t, filepath.Join(leaf, fmt.Sprintf("file-%02d.go", n)), "package a\n")
	}
	file := filepath.Join(leaf, "file-00.go")
	outside := filepath.Join(outer, "linked.go")
	c.Assert(os.Link(file, outside), qt.IsNil)
	if _, ok := fileGeneration(file); !ok {
		t.Skip("filesystem cannot supply qualified file generations")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 32, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.reuseTree, qt.IsNotNil)
	var index int
	for n, node := range snapshot.reuseTree.nodes {
		if node.path == leaf {
			index = n
			break
		}
	}
	c.Assert(snapshot.reuseTree.nodes[index].path, qt.Equals, leaf)
	parent, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(parent.Close(), qt.IsNil) })
	if !shallowDirectoryFilesystem(parent) {
		t.Skip("filesystem does not support APFS bulk verification")
	}
	before, err := parent.Lstat("leaf")
	c.Assert(err, qt.IsNil)
	cache := reuseParentCache{manifest: snapshot.reuseTree, reusePath: newContentReuseDomains(), reuseFS: make(map[uint64]bool)}
	check := func() (bool, bool) {
		return cache.validateBulkLeaf(t.Context(), parent, "leaf", before, snapshot.Entries, index)
	}
	handled, valid := check()
	c.Assert(handled && valid, qt.IsTrue)
	write(t, outside, "package b\n")
	modified := snapshot.Entries[file].Modified
	c.Assert(os.Chtimes(outside, modified, modified), qt.IsNil)
	_, valid = check()
	c.Check(valid, qt.IsFalse)
	observed, err := ScanReuse(t.Context(), options, snapshot)
	c.Assert(err, qt.IsNil)
	c.Check(observed.Revision, qt.Not(qt.Equals), snapshot.Revision)

	c.Assert(os.Rename(leaf, filepath.Join(outer, "relocated")), qt.IsNil)
	c.Assert(unix.Mkfifo(leaf, 0o600), qt.IsNil)
	_, valid = check()
	c.Check(valid, qt.IsFalse)
	c.Assert(os.Remove(leaf), qt.IsNil)
	c.Assert(os.Symlink(filepath.Join(outer, "relocated"), leaf), qt.IsNil)
	_, valid = check()
	c.Check(valid, qt.IsFalse)
}
