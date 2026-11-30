package watch

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// O_NOFOLLOW_ANY applies to every component on the macOS versions supported
// by the Go toolchain. Aliases fall back to portable resolution.
func sameDirectRoot(path string, expected fs.FileInfo) (bool, bool) {
	info, ok := expected.Sys().(*syscall.Stat_t)
	if !ok {
		return false, false
	}
	fd, err := unix.Open(path+"/.", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW_ANY, 0)
	if err != nil {
		return false, false
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	closeErr := unix.Close(fd)
	if statErr != nil || closeErr != nil {
		return false, false
	}
	return stat.Dev == info.Dev && stat.Ino == info.Ino, true
}
