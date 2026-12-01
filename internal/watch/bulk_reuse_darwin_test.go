package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestBulkDirectoryProofReadsSnapshotInputs(t *testing.T) {
	c := qt.New(t)
	outer := parallelReuseTempDir(t)
	root := filepath.Join(outer, "inputs")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	const content = "package a\n"
	for n := range minimumParallelReuseEntries {
		write(t, filepath.Join(root, fmt.Sprintf("input-%03d.go", n)), content)
	}
	write(t, filepath.Join(root, ".git"), "not an input")
	selected := filepath.Join(root, "input-000.go")
	outside := filepath.Join(outer, "alias.go")
	c.Assert(os.Link(selected, outside), qt.IsNil)
	if _, ok := fileGeneration(selected); !ok {
		t.Skip("filesystem cannot supply qualified file generations")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(baseline.reuseTree, qt.IsNotNil)
	directory, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(directory.Close(), qt.IsNil) })
	before, err := directory.Stat(".")
	c.Assert(err, qt.IsNil)
	c.Assert(baseline.reuseTree.roots, qt.HasLen, 1)
	index := baseline.reuseTree.roots[0]
	c.Assert(baseline.reuseTree.nodes[index].path, qt.Equals, root)
	var proof bulkDirectoryProof
	matches := func(snapshot Snapshot) bool {
		return proof.matches(t.Context(), directory, before, snapshot.reuseTree, snapshot.Entries, index)
	}
	c.Assert(matches(baseline), qt.IsTrue)
	unchanged, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(unchanged.HashedBytes, qt.Equals, int64(0))
	c.Check(unchanged.Revision, qt.Equals, baseline.Revision)

	original := baseline.Entries[selected]
	write(t, outside, "package b\n")
	c.Assert(os.Chtimes(outside, original.Modified, original.Modified), qt.IsNil)
	c.Check(matches(baseline), qt.IsFalse)
	changed, err := ScanReuse(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(changed.Revision, qt.Not(qt.Equals), baseline.Revision)
	c.Assert(matches(changed), qt.IsTrue)

	file, err := os.OpenFile(outside, os.O_RDWR, 0)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	mapped, err := unix.Mmap(int(file.Fd()), 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	c.Assert(err, qt.IsNil)
	mapped[8] = 'c'
	c.Check(matches(changed), qt.IsFalse)
	c.Assert(unix.Munmap(mapped), qt.IsNil)
	c.Assert(os.Chtimes(outside, original.Modified, original.Modified), qt.IsNil)
	changed, err = ScanReuse(t.Context(), options, changed)
	c.Assert(err, qt.IsNil)
	c.Assert(matches(changed), qt.IsTrue)

	added := filepath.Join(root, "added.go")
	write(t, added, content)
	c.Check(matches(changed), qt.IsFalse)
	c.Assert(os.Remove(added), qt.IsNil)
	c.Assert(matches(changed), qt.IsTrue)
	replacement := filepath.Join(outer, "replacement.go")
	write(t, replacement, content)
	c.Assert(os.Chtimes(replacement, original.Modified, original.Modified), qt.IsNil)
	c.Assert(os.Rename(replacement, selected), qt.IsNil)
	c.Check(matches(changed), qt.IsFalse)
}
