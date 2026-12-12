package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/windows"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/ownerfs"
)

// The first connection to a WAL database resets the WAL index. Windows
// refuses to truncate a file that another handle maps. Since SQLite 3.54
// (modernc.org/sqlite v1.64.0) the reset then writes zeros over the index
// header instead, so a mapped index no longer stops the store. If that
// write fails too, the open fails with an I/O error. The volume has space,
// so startup reports the error instead of running without the store.
func TestStartPersisterWithAMappedWALIndex(t *testing.T) {
	t.Run("sqlite zeroes the mapped index", func(t *testing.T) {
		c := qt.New(t)
		dir, walIndex := closedArtifactStore(t)
		release := mapWALIndex(t, walIndex)

		persister, closeStore, unavailable, err := startPersister(t.Context(), dir, "test-build", nil)
		c.Assert(err, qt.IsNil)
		c.Assert(persister, qt.IsNotNil)
		c.Assert(unavailable, qt.Equals, "")
		c.Assert(closeStore(), qt.IsNil)
		release()
	})

	t.Run("an index header sqlite cannot write stops startup", func(t *testing.T) {
		c := qt.New(t)
		dir, walIndex := closedArtifactStore(t)
		release := mapWALIndex(t, walIndex, func(file windows.Handle) {
			// A byte-range lock from another handle makes WriteFile on the
			// header fail with ERROR_LOCK_VIOLATION. The handle's close
			// releases it.
			c.Assert(windows.LockFileEx(file, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
				0, 8, 0, new(windows.Overlapped)), qt.IsNil)
		})

		persister, closeStore, unavailable, err := startPersister(t.Context(), dir, "test-build", nil)
		if closeStore != nil {
			c.Check(closeStore(), qt.IsNil)
		}
		c.Assert(persister == nil && closeStore == nil && unavailable == "", qt.IsTrue)
		failure, ok := errors.AsType[*sqlite.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("opening the locked WAL index: %v", err))
		c.Assert(failure.Code(), qt.Equals, sqlite3.SQLITE_IOERR_WRITE)
		c.Assert(artifactstore.StorageFailure(err), qt.IsFalse)

		release()
		persister, closeStore, unavailable, err = startPersister(t.Context(), dir, "test-build", nil)
		c.Assert(err, qt.IsNil)
		c.Assert(persister, qt.IsNotNil)
		c.Assert(unavailable, qt.Equals, "")
		c.Assert(closeStore(), qt.IsNil)
	})
}

// closedArtifactStore creates a store, closes it cleanly so that SQLite
// removes the WAL index, and checks that the volume has space.
func closedArtifactStore(t *testing.T) (dir, walIndex string) {
	t.Helper()
	c := qt.New(t)
	dir = artifactStoreDir(t)
	persister, closeStore, unavailable, err := startPersister(t.Context(), dir, "test-build", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(persister, qt.IsNotNil)
	c.Assert(unavailable, qt.Equals, "")
	c.Assert(closeStore(), qt.IsNil)

	databases, err := filepath.Glob(filepath.Join(dir, "*.db"))
	c.Assert(err, qt.IsNil)
	c.Assert(databases, qt.HasLen, 1)
	path, err := windows.UTF16PtrFromString(dir + string(os.PathSeparator))
	c.Assert(err, qt.IsNil)
	var available uint64
	c.Assert(windows.GetDiskFreeSpaceEx(path, &available, nil, nil), qt.IsNil)
	c.Assert(available > 0, qt.IsTrue)
	return dir, databases[0] + "-shm"
}

// mapWALIndex creates a short WAL index and maps it read-only through a
// separate handle, so SQLite cannot truncate it. prepare may change the
// handle before SQLite opens the index. The returned function releases the
// mapping and the handle; cleanup calls it if the test does not.
func mapWALIndex(t *testing.T, walIndex string, prepare ...func(windows.Handle)) (release func()) {
	t.Helper()
	c := qt.New(t)
	file, err := ownerfs.Open(walIndex, os.O_RDWR|os.O_CREATE|os.O_EXCL)
	c.Assert(err, qt.IsNil)
	released := false
	var mapping windows.Handle
	var view uintptr
	release = func() {
		if released {
			return
		}
		released = true
		if view != 0 {
			c.Check(windows.UnmapViewOfFile(view), qt.IsNil)
		}
		if mapping != 0 {
			c.Check(windows.CloseHandle(mapping), qt.IsNil)
		}
		c.Check(file.Close(), qt.IsNil)
	}
	t.Cleanup(release)
	c.Assert(file.Truncate(4096), qt.IsNil)
	handle := windows.Handle(file.Fd())
	mapping, err = windows.CreateFileMapping(handle, nil, windows.PAGE_READONLY, 0, 0, nil)
	c.Assert(err, qt.IsNil)
	view, err = windows.MapViewOfFile(mapping, windows.FILE_MAP_READ, 0, 0, 0)
	c.Assert(err, qt.IsNil)
	for _, change := range prepare {
		change(handle)
	}
	return release
}
