package watch

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestCheckoutCursorRechecksLiveChildName(t *testing.T) {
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
	file, _, err := openBulkDirectory(parent, "child")
	if err != nil {
		t.Fatal(err)
	}
	if !cursors.retain(child, file, false) {
		t.Fatalf("could not retain cursor: %v", file.Close())
	}
	returned, _ := cursors.take(parent, "child", child)
	if returned != file {
		t.Fatal("an unchanged child could not borrow its cursor")
	}
	if !cursors.retain(child, returned, true) {
		t.Fatal("could not park borrowed cursor")
	}
	if err := os.Rename(child, child+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child+"-old", child); err != nil {
		t.Fatal(err)
	}
	if returned, _ := cursors.take(parent, "child", child); returned != nil {
		cursors.retain(child, returned, true)
		t.Fatal("a symlink replacement retained the previous directory cursor")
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
