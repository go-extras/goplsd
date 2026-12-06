package artifactstore

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// fullFileSystem lists the errors a file operation returns when the volume
// or the user's quota has no room. Windows reports these codes, not the
// ENOSPC that Go defines for portability, and errors.Is does not map one
// to the other.
var fullFileSystem = []error{
	windows.ERROR_DISK_FULL,
	windows.ERROR_HANDLE_DISK_FULL,
	windows.ERROR_DISK_QUOTA_EXCEEDED,
}

// The Windows VFS can report SQLITE_IOERR_TRUNCATE when growing the WAL
// index on a full volume. The code also covers unrelated I/O errors, so
// classify it only if Windows confirms that the current user has no space.
func classifyStoreOpenError(dir string, err error) error {
	failure, ok := errors.AsType[*sqlite.Error](err)
	if !ok || failure.Code() != sqlite3.SQLITE_IOERR_TRUNCATE {
		return err
	}
	if !os.IsPathSeparator(dir[len(dir)-1]) {
		dir += string(os.PathSeparator)
	}
	path, pathErr := windows.UTF16PtrFromString(dir)
	if pathErr != nil {
		return err
	}
	var available uint64
	if windows.GetDiskFreeSpaceEx(path, &available, nil, nil) != nil || available != 0 {
		return err
	}
	return errors.Join(err, windows.ERROR_DISK_FULL)
}
