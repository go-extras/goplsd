package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestBulkShallowProofKeepsFileAndMembershipFences(t *testing.T) {
	c := qt.New(t)
	parent := parallelReuseTempDir(t)
	path := filepath.Join(parent, "package")
	c.Assert(os.Mkdir(path, 0o700), qt.IsNil)
	root, err := os.OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	if !shallowDirectoryFilesystem(root) {
		t.Skip("filesystem is not APFS")
	}
	const content = "package a\n"
	for n := range minimumParallelReuseEntries {
		write(t, filepath.Join(path, fmt.Sprintf("input-%03d.go", n)), content)
	}
	c.Assert(os.Mkdir(filepath.Join(path, "untracked"), 0o700), qt.IsNil)
	selected := filepath.Join(path, "input-000.go")
	linked := filepath.Join(parent, "alias.go")
	c.Assert(os.Link(selected, linked), qt.IsNil)
	c.Assert(os.Symlink(linked, filepath.Join(path, ".hidden")), qt.IsNil)
	options, err := Pin(Options{
		ShallowRoots: []string{path}, MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1,
	})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(baseline.reuseTree, qt.IsNotNil)
	group, ok := baseline.reuseTree.bulkShallow[path]
	c.Assert(ok, qt.IsTrue)
	files := baseline.reuseTree.shallow[group].bulkFiles
	c.Assert(files, qt.HasLen, minimumParallelReuseEntries)
	cache := reuseParentCache{options: options, manifest: baseline.reuseTree, opened: make(map[string]*os.Root),
		reusePath: newContentReuseDomains(), reuseFS: make(map[uint64]bool)}
	defer cache.close()
	c.Assert(cache.validate(t.Context(), baseline.Entries, files[0]), qt.IsTrue)
	c.Check(cache.shallowPath, qt.Equals, path)
	c.Check(cache.shallowOK, qt.IsTrue)
	seeded, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(seeded.HashedBytes, qt.Equals, int64(0))

	var proof bulkDirectoryProof
	matches := func() bool {
		return proof.matchesShallow(t.Context(), root, baseline.reuseTree, baseline.Entries, files)
	}
	added := filepath.Join(path, "added.go")
	write(t, added, content)
	c.Check(matches(), qt.IsTrue) // The directory-membership fence handles additions.
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.Remove(added), qt.IsNil)
	c.Assert(matches(), qt.IsTrue)

	// #nosec G304 -- The test created the hard link in its own fixture.
	file, err := os.OpenFile(linked, os.O_RDWR, 0)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	mapped, err := unix.Mmap(int(file.Fd()), 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	c.Assert(err, qt.IsNil)
	c.Check(matches(), qt.IsFalse)
	c.Assert(unix.Munmap(mapped), qt.IsNil)
	write(t, linked, "package b\n")
	modified := baseline.Entries[selected].Modified
	c.Assert(os.Chtimes(linked, modified, modified), qt.IsNil)
	c.Check(matches(), qt.IsFalse)
	updated, err := ScanReuse(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Check(updated.Revision, qt.Not(qt.Equals), seeded.Revision)
}
