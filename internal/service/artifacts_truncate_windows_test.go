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

func TestStartPersisterRefusesAMappedWALIndex(t *testing.T) {
	c := qt.New(t)
	dir := artifactStoreDir(t)
	ctx := t.Context()
	persister, closeStore, unavailable, err := startPersister(ctx, dir, "test-build", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(persister, qt.IsNotNil)
	c.Assert(unavailable, qt.Equals, "")
	c.Assert(closeStore(), qt.IsNil)

	databases, err := filepath.Glob(filepath.Join(dir, "*.db"))
	c.Assert(err, qt.IsNil)
	c.Assert(databases, qt.HasLen, 1)
	walIndex := databases[0] + "-shm"
	path, err := windows.UTF16PtrFromString(dir + string(os.PathSeparator))
	c.Assert(err, qt.IsNil)
	var available uint64
	c.Assert(windows.GetDiskFreeSpaceEx(path, &available, nil, nil), qt.IsNil)
	c.Assert(available > 0, qt.IsTrue)

	t.Run("sqlite cannot resize the mapped index", func(t *testing.T) {
		c := qt.New(t)
		file, err := ownerfs.Open(walIndex, os.O_RDWR|os.O_CREATE|os.O_EXCL)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
		c.Assert(file.Truncate(4096), qt.IsNil)

		// SQLite resizes the WAL index when it opens. Windows refuses that
		// while a separate handle still maps the file.
		mapping, err := windows.CreateFileMapping(windows.Handle(file.Fd()), nil, windows.PAGE_READONLY, 0, 0, nil)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(windows.CloseHandle(mapping), qt.IsNil) })
		view, err := windows.MapViewOfFile(mapping, windows.FILE_MAP_READ, 0, 0, 0)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(windows.UnmapViewOfFile(view), qt.IsNil) })

		persister, closeStore, unavailable, err := startPersister(ctx, dir, "test-build", nil)
		if closeStore != nil {
			t.Cleanup(func() { c.Check(closeStore(), qt.IsNil) })
		}
		c.Assert(persister == nil && closeStore == nil && unavailable == "", qt.IsTrue)
		failure, ok := errors.AsType[*sqlite.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("opening the mapped WAL index: %v", err))
		c.Assert(failure.Code(), qt.Equals, sqlite3.SQLITE_IOERR_TRUNCATE)
		c.Assert(artifactstore.StorageFailure(err), qt.IsFalse)
	})

	persister, closeStore, unavailable, err = startPersister(ctx, dir, "test-build", nil)
	c.Assert(err, qt.IsNil)
	c.Assert(persister, qt.IsNotNil)
	c.Assert(unavailable, qt.Equals, "")
	c.Assert(closeStore(), qt.IsNil)
}
