package watch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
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

func TestShallowObservationRechecksDirectoryAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged directory access checks")
	}
	c := qt.New(t)
	path := parallelReuseTempDir(t)
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(path, fmt.Sprintf("input-%03d.go", i)), "package p\n")
	}
	options, err := Pin(Options{ShallowRoots: []string{path}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	initial, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	observer := NewSnapshotObservation(options, initial, nil)
	t.Cleanup(observer.Close)
	for range 2 {
		snapshot, err := observer.Observe(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(snapshot.Revision, qt.Equals, initial.Revision)
	}
	info, err := os.Lstat(path)
	c.Assert(err, qt.IsNil)
	// #nosec G204 -- The fixed system tool changes only the directory created by this test.
	c.Assert(exec.Command("/bin/chmod", "+a", "everyone deny list", path).Run(), qt.IsNil)
	t.Cleanup(func() {
		// #nosec G204 -- Remove the test ACL from the same owned temporary directory.
		c.Check(exec.Command("/bin/chmod", "-N", path).Run(), qt.IsNil)
	})
	after, err := os.Lstat(path)
	c.Assert(err, qt.IsNil)
	c.Check(after.Mode(), qt.Equals, info.Mode())
	_, err = observer.Observe(t.Context())
	c.Check(err, qt.IsNotNil)
}

func TestSplitBulkProofsLiveForOneObservation(t *testing.T) {
	manifest := &reuseManifest{bulkShallow: map[string]int{"bulk": 0, "unsplit": 1}}
	for _, base := range []string{"bulk", "bulk", "bulk", "small", "small", "unsplit"} {
		manifest.nodes = append(manifest.nodes, reuseManifestNode{base: base, subtreeSize: 1})
	}
	partitions := [][]int{{0}, {1}, {2, 3}, {4, 5}}
	for _, current := range []bool{false, true} {
		shared := splitBulkProofs(manifest, partitions)
		if len(shared) != 1 || shared["bulk"] == nil {
			t.Fatal("only split bulk directories should share a proof")
		}
		var workers sync.WaitGroup
		var calls atomic.Int32
		for range 3 {
			workers.Go(func() {
				result := shared["bulk"].check(func() bool { calls.Add(1); return current })
				if result != current {
					t.Errorf("got %t, want %t", result, current)
				}
			})
		}
		workers.Wait()
		if calls.Load() != 1 {
			t.Errorf("got %d bulk attempts in one observation", calls.Load())
		}
	}
}
