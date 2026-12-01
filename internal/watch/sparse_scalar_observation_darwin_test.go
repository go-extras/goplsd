package watch

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestDarwinSparseAttributesRejectMappedFile(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	name := filepath.Join(root, "file.go")
	write(t, name, "package a\n")
	if _, ok := fileGeneration(name); !ok {
		t.Skip("filesystem cannot supply qualified file generations")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 32, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	entry := snapshot.Entries[name]
	c.Assert(entry.ReuseIdentity != ([reuseIdentitySize]byte{}), qt.IsTrue)
	directory, err := os.Open(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(directory.Close(), qt.IsNil) })
	original, err := os.Stat(name)
	c.Assert(err, qt.IsNil)
	stat, ok := original.Sys().(*syscall.Stat_t)
	c.Assert(ok && stat.Dev >= 0, qt.IsTrue)
	c.Assert(sparseFileAttributesMatch(directory, "file.go", uint32(stat.Dev), entry), qt.IsTrue)

	file, err := os.OpenFile(name, os.O_RDWR, 0)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	mapped, err := unix.Mmap(int(file.Fd()), 0, len("package a\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(unix.Munmap(mapped), qt.IsNil) })
	copy(mapped, "package b\n")
	c.Check(sparseFileAttributesMatch(directory, "file.go", uint32(stat.Dev), entry), qt.IsFalse)
	updated, err := ScanReuse(t.Context(), options, snapshot)
	c.Assert(err, qt.IsNil)
	c.Check(updated.Revision, qt.Not(qt.Equals), snapshot.Revision)
}
