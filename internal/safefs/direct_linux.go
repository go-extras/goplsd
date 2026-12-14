package safefs

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// IsDirectPath proves that an existing, clean absolute path has no symlink
// components. A failed or unsupported lookup leaves normal resolution in charge.
// This is a spelling check only. Callers must still bind any subsequent read.
func IsDirectPath(path string) bool {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) {
		return false
	}
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &how)
	if err != nil {
		return false
	}
	return unix.Close(fd) == nil
}
