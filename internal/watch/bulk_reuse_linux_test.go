package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestLinuxSubtreeWithSiblingLink(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	plain := filepath.Join(root, "plain")
	empty := filepath.Join(plain, "nested", "empty")
	c.Assert(os.MkdirAll(empty, 0o700), qt.IsNil)
	c.Assert(os.Mkdir(filepath.Join(plain, "clean"), 0o700), qt.IsNil)
	old := time.Now().Add(-time.Hour)
	for i := range minimumParallelReuseEntries {
		path := filepath.Join(plain, "nested", fmt.Sprintf("source-%04d.go", i))
		write(t, path, "package p\n")
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
	}
	link := filepath.Join(root, "current")
	c.Assert(os.Symlink("plain/nested/source-0000.go", link), qt.IsNil)
	options := testOptions(root)
	options.FilterRoot = root
	options.Filters = []string{"-**/node_modules"}
	options.Roots = append(options.Roots, plain)
	initial, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(initial.HasAliases, qt.IsTrue)
	c.Assert(initial.reuseTree, qt.IsNotNil)
	c.Assert(initial.reuseTree.subtrees, qt.IsTrue)
	s := scanner{ctx: t.Context(), previous: initial.Entries, subtrees: initial.reuseTree, cutoff: time.Now().Add(-sourceModTimeCutoff)}
	_, ok := s.bulkSubtreeIndex(root)
	c.Assert(ok, qt.IsFalse)
	index, ok := s.bulkSubtreeIndex(plain)
	c.Assert(ok, qt.IsTrue)
	dir, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(dir.Close(), qt.IsNil) })
	match := func() bool {
		t.Helper()
		info, err := dir.Lstat("plain")
		c.Assert(err, qt.IsNil)
		return s.verifyBulkSubtree(dir, "plain", info, index, &s.bulk)
	}
	check := func(expected bool) {
		t.Helper()
		// Each independent scan starts with a new proof.
		s.bulk = bulkDirectoryProof{}
		c.Assert(match(), qt.Equals, expected)
		next, err := ScanReuse(t.Context(), options, initial)
		c.Assert(err, qt.IsNil)
		complete, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil)
		c.Assert(next.Revision, qt.Equals, complete.Revision)
		c.Assert(next.Bytes, qt.Equals, complete.Bytes)
		c.Assert(next.SameFileLinks(complete), qt.IsTrue)
		if expected {
			c.Assert(next.Revision, qt.Equals, initial.Revision)
		}
	}
	check(true)
	unchanged, err := ScanReuse(t.Context(), options, initial)
	c.Assert(err, qt.IsNil)
	c.Assert(unchanged.reuseTree, qt.Equals, initial.reuseTree)
	// A new excluded name rejects the subtree proof. The full walk must
	// still apply the filter, leaving the published revision unchanged.
	hidden := filepath.Join(empty, "node_modules")
	c.Assert(os.Mkdir(hidden, 0o700), qt.IsNil)
	write(t, filepath.Join(hidden, "ignored.go"), "package hidden\n")
	check(false)
	filtered, err := ScanReuse(t.Context(), options, initial)
	c.Assert(err, qt.IsNil)
	c.Assert(filtered.Revision, qt.Equals, initial.Revision)
	c.Assert(os.Remove(filepath.Join(hidden, "ignored.go")), qt.IsNil)
	c.Assert(os.Remove(hidden), qt.IsNil)
	check(true)

	extra := filepath.Join(empty, "new.go")
	write(t, extra, "package p\n")
	check(false)
	c.Assert(os.Remove(extra), qt.IsNil)
	// Even if the tree is restored before fallback gets there, it must
	// not retry the same suffix at each level. A sibling is still eligible.
	for _, path := range []string{filepath.Dir(empty), empty, plain, filepath.Join(plain, "clean")} {
		parent, err := os.OpenRoot(filepath.Dir(path))
		c.Assert(err, qt.IsNil)
		name := filepath.Base(path)
		info, err := parent.Lstat(name)
		c.Assert(err, qt.IsNil)
		child, found := s.bulkSubtreeIndex(path)
		c.Assert(found, qt.IsTrue)
		ok := s.verifyBulkSubtree(parent, name, info, child, &s.bulk)
		c.Assert(parent.Close(), qt.IsNil)
		c.Assert(ok, qt.Equals, name == "clean", qt.Commentf("revisited %s", name))
	}
	check(true)

	source := filepath.Join(plain, "nested", "source-0001.go")
	c.Assert(os.Chmod(source, 0o400), qt.IsNil)
	check(false)
	c.Assert(os.Chmod(source, 0o600), qt.IsNil)
	check(true)
	c.Assert(os.Rename(source, source+".new"), qt.IsNil)
	check(false)
	c.Assert(os.Rename(source+".new", source), qt.IsNil)
	check(true)
	write(t, source, "package q\n")
	check(false)
	write(t, source, "package p\n")
	c.Assert(os.Chtimes(source, old, old), qt.IsNil)
	check(true)

	// Replacing an empty directory changes its incarnation even if its mode
	// and contents are identical. Its old name still has to resolve.
	saved := filepath.Join(root, "saved")
	c.Assert(os.Rename(empty, saved), qt.IsNil)
	c.Assert(os.Mkdir(empty, 0o700), qt.IsNil)
	check(false)
	c.Assert(os.Remove(empty), qt.IsNil)
	c.Assert(os.Symlink("../../saved", empty), qt.IsNil)
	check(false)
	c.Assert(os.Remove(empty), qt.IsNil)
	c.Assert(os.Rename(saved, empty), qt.IsNil)
	check(true)
}

func TestLinuxSubtreeFence(t *testing.T) {
	before := unix.Statx_t{Ino: 17, Dev_major: 1, Dev_minor: 4, Mode: unix.S_IFDIR | 0o700, Size: 4096}
	c := qt.New(t)
	c.Assert(sameSubtreeDirectory(&before, &before), qt.IsTrue)
	for _, row := range []struct {
		name   string
		change func(*unix.Statx_t)
	}{
		{"device", func(s *unix.Statx_t) { s.Dev_major++ }},
		{"minor", func(s *unix.Statx_t) { s.Dev_minor++ }},
		{"inode", func(s *unix.Statx_t) { s.Ino++ }},
		{"birth", func(s *unix.Statx_t) { s.Btime.Nsec++ }},
		{"mode", func(s *unix.Statx_t) { s.Mode |= unix.S_ISVTX }},
		{"size", func(s *unix.Statx_t) { s.Size++ }},
		{"mtime", func(s *unix.Statx_t) { s.Mtime.Nsec++ }},
		{"ctime", func(s *unix.Statx_t) { s.Ctime.Nsec++ }},
	} {
		t.Run(row.name, func(t *testing.T) {
			changed := before
			row.change(&changed)
			qt.New(t).Assert(sameSubtreeDirectory(&before, &changed), qt.IsFalse)
		})
	}
}
