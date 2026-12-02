package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestShallowDirectoryGenerationProof(t *testing.T) {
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
	for n := range minimumParallelReuseEntries {
		write(t, filepath.Join(path, fmt.Sprintf("input-%03d.go", n)), "package p\n")
	}
	ignored := filepath.Join(path, "untracked")
	c.Assert(os.Mkdir(ignored, 0o700), qt.IsNil)
	options, err := Pin(Options{
		ShallowRoots: []string{path}, MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1,
	})
	c.Assert(err, qt.IsNil)
	binding := options.bindings[path]
	before, qualified := observeShallowDirectory(binding)
	c.Assert(qualified, qt.IsTrue)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(baseline.reuseTree, qt.IsNotNil)
	c.Assert(baseline.reuseTree.shallow[0].membership, qt.Equals, shallowDirectoryState{})

	seeded, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(seeded.reuseTree.shallow[0].membership, qt.Equals, before)
	c.Check(baseline.reuseTree.shallow[0].membership, qt.Equals, shallowDirectoryState{})
	repeated, reused, err := reuseUnchangedSnapshot(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(repeated.reuseTree, qt.Equals, seeded.reuseTree)

	// Benign directory membership changes must refresh the evidence without
	// changing the indexed inputs or mutating the prior manifest.
	c.Assert(os.Mkdir(filepath.Join(path, "another-directory"), 0o700), qt.IsNil)
	refreshed, reused, err := reuseUnchangedSnapshot(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(refreshed.Revision, qt.Equals, seeded.Revision)
	c.Check(seeded.reuseTree.shallow[0].membership, qt.Equals, before)
	c.Check(refreshed.reuseTree.shallow[0].membership, qt.Not(qt.Equals), before)
	seeded = refreshed
	before = seeded.reuseTree.shallow[0].membership

	// A regular child replacement under the exact former directory name must
	// invalidate the proof even if the directory's mtime is restored.
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	replacement := filepath.Join(parent, "replacement")
	write(t, replacement, "new immediate input")
	c.Assert(unix.RenameatxNp(unix.AT_FDCWD, ignored, unix.AT_FDCWD, replacement, unix.RENAME_SWAP), qt.IsNil)
	c.Assert(os.Chtimes(path, info.ModTime(), info.ModTime()), qt.IsNil)
	after, qualified := observeShallowDirectory(binding)
	c.Assert(qualified, qt.IsTrue)
	c.Check(after, qt.Not(qt.Equals), before)
	c.Check(after[84:88], qt.Not(qt.DeepEquals), before[84:88])
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	fresh, err := ScanReuse(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Check(fresh.Entries[ignored].Mode.IsRegular(), qt.IsTrue)
	c.Check(fresh.Revision, qt.Not(qt.Equals), seeded.Revision)

	if os.Geteuid() != 0 {
		// #nosec G302 -- Owner-only directory access intentionally omits list permission.
		c.Assert(os.Chmod(path, 0o300), qt.IsNil)
		_, qualified = observeShallowDirectory(binding)
		c.Check(qualified, qt.IsFalse)
		// #nosec G302 -- Restore owner-only list and search access on the temporary directory.
		c.Assert(os.Chmod(path, 0o700), qt.IsNil)
	}

	moved := filepath.Join(parent, "moved")
	c.Assert(os.Rename(path, moved), qt.IsNil)
	c.Assert(os.Mkdir(path, 0o700), qt.IsNil)
	_, qualified = observeShallowDirectory(binding)
	c.Check(qualified, qt.IsFalse)
	c.Assert(os.Remove(path), qt.IsNil)
	c.Assert(os.Symlink(moved, path), qt.IsNil)
	_, qualified = observeShallowDirectory(binding)
	c.Check(qualified, qt.IsFalse)
}
