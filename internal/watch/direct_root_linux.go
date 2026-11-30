package watch

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// sameDirectRoot resolves all pathname components in one kernel operation.
// A symlink or an unavailable syscall leaves the portable resolution in charge.
func sameDirectRoot(path string, expected fs.FileInfo) (bool, bool) {
	info, ok := expected.Sys().(*syscall.Stat_t)
	if !ok {
		return false, false
	}
	how := unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	fd, err := unix.Openat2(unix.AT_FDCWD, path+"/.", &how)
	if err != nil {
		return false, false
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	closeErr := unix.Close(fd)
	if statErr != nil || closeErr != nil {
		return false, false
	}
	return uint64(stat.Dev) == uint64(info.Dev) && uint64(stat.Ino) == uint64(info.Ino), true
}
