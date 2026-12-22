package watch

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestCheckoutCursorKeepsTheObservedInodeAlive(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Open(root) // #nosec G304 -- root is the test's owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	cursors := newCheckoutDirectoryCursors()
	if cursors == nil {
		t.Skip("retained checkout cursors unavailable within the descriptor limit")
	}
	t.Cleanup(cursors.clear)
	file, opened, err := openBulkDirectory(int(parent.Fd()), "child")
	if err != nil {
		t.Fatal(err)
	}
	if !cursors.retain(child, file, opened, false) {
		t.Fatalf("could not retain cursor: %v", file.Close())
	}
	returned, info := cursors.take(child)
	if returned != file {
		t.Fatal("an unchanged child could not borrow its cursor")
	}
	if !cursors.retain(child, returned, info, true) {
		t.Fatal("could not park borrowed cursor")
	}
	if err := os.Rename(child, child+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child+"-old", child); err != nil {
		t.Fatal(err)
	}
	replacement, err := os.Lstat(child)
	if err != nil {
		t.Fatal(err)
	}
	returned, info = cursors.take(child)
	if returned == nil || !cursors.retain(child, returned, info, true) {
		t.Fatal("could not park borrowed cursor after replacement")
	}
	if returned != file || os.SameFile(info, replacement) {
		t.Fatal("a replacement rebound the retained cursor")
	}
	if opened, _, err := openBulkDirectory(int(parent.Fd()), "child"); err == nil {
		t.Fatalf("the current directory entry was resolved through its symlink: %v", opened.Close())
	}
}

func TestCheckoutCursorBindingRequiresDeviceAndInode(t *testing.T) {
	root := t.TempDir()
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
	opened, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !sameCheckoutCursorBinding(int(parent.Fd()), "child", opened) {
		t.Fatal("the current directory did not match its own binding")
	}
	// Change only the recorded identity. A real replacement can also
	// change timestamps, masking a missing device or inode comparison.
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected directory metadata type %T", opened.Sys())
	}
	stat.Dev ^= 1
	if sameCheckoutCursorBinding(int(parent.Fd()), "child", opened) {
		t.Fatal("accepted the same inode on a different device")
	}
	stat.Dev ^= 1
	stat.Ino ^= 1
	if sameCheckoutCursorBinding(int(parent.Fd()), "child", opened) {
		t.Fatal("accepted a different inode on the same device")
	}
}

func TestDeepDirectoryFenceRejectsRestoredModificationTime(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	second := filepath.Join(root, "other")
	for _, path := range []string{first, second} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Unix(1_000_000, 0)
	stampRoot := func() {
		t.Helper()
		if err := os.Chtimes(root, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	stampRoot()
	directory, err := os.Open(root) // #nosec G304 -- root is the test's owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
	})
	before, err := directory.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", first); err != nil {
		t.Fatal(err)
	}
	stampRoot()
	after, err := directory.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Mode() != after.Mode() ||
		before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("the replacement failed to preserve the basic directory fence")
	}
	if sameDeepDirectoryFence(before, after) {
		t.Fatal("a namespace replacement with restored mtime passed the directory fence")
	}
}

func TestCheckoutCursorBulkRechecksReadAndSearchAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the permission probe requires an ordinary user")
	}
	child := filepath.Join(t.TempDir(), "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "entry"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(child, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// #nosec G302 -- Restore owner search permission on the test directory for cleanup.
		if err := os.Chmod(child, 0o700); err != nil {
			t.Error(err)
		}
		if err := unix.Close(fd); err != nil {
			t.Error(err)
		}
	})
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: deepFileAttributes | unix.ATTR_CMN_ERROR,
		Fileattr: unix.ATTR_FILE_DATALENGTH}
	page := make([]byte, 4096)
	for _, mode := range []os.FileMode{0o400, 0o100} {
		if err := os.Chmod(child, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		//nolint:staticcheck // Exercise the same documented Darwin ABI as the freshness proof.
		// #nosec G103 G115 -- The live descriptor is nonnegative, and the synchronous syscall retains no pointers.
		if _, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTBULK, uintptr(fd), uintptr(unsafe.Pointer(&attributes)),
			uintptr(unsafe.Pointer(&page[0])), uintptr(len(page)), unix.FSOPT_ATTR_CMN_EXTENDED, 0); errno != unix.EACCES {
			t.Fatalf("bulk enumeration with mode %o returned %v, want EACCES", mode, errno)
		}
	}
}

func TestCheckoutCursorSharesTheLaunchBudget(t *testing.T) {
	a, b := newCheckoutDirectoryCursors(), newCheckoutDirectoryCursors()
	if a == nil || b == nil {
		t.Skip("no room for retained checkout directories")
	}
	if a.limit > 512 || a.limit != b.limit {
		t.Fatalf("cursor budgets %d and %d", a.limit, b.limit)
	}
	t.Cleanup(a.clear)
	t.Cleanup(b.clear)
	// Use one free slot rather than opening hundreds of directories.
	base := retainedCheckoutCursors.Load()
	a.limit = base + 1
	b.limit = a.limit
	park := func(c *checkoutDirectoryCursors) bool {
		dir := t.TempDir()
		f, err := os.Open(dir) // #nosec G304 -- The test created this directory.
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.Stat()
		if err != nil {
			t.Fatal(errors.Join(err, f.Close()))
		}
		if c.retain(dir, f, info, false) {
			return true
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return false
	}
	if !park(a) || park(b) {
		t.Fatal("two checkouts must share one available slot")
	}
	a.clear()
	if !park(b) {
		t.Fatal("the second checkout could not reuse the released slot")
	}
	b.clear()
	if n := retainedCheckoutCursors.Load(); n != base {
		t.Fatalf("retained %d cursors, started at %d", n, base)
	}
}
