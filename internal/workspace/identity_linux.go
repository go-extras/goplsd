package workspace

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func incarnation(path string) (string, error) {
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME|unix.STATX_CTIME, &stat); err != nil {
		if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
			return "", err
		}
		var fallback unix.Stat_t
		if err := unix.Lstat(path, &fallback); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d:%d:%d:%d", fallback.Dev, fallback.Ino, fallback.Ctim.Sec, fallback.Ctim.Nsec), nil
	}
	clock := stat.Btime
	if stat.Mask&unix.STATX_BTIME == 0 {
		// Filesystems without birth times conservatively invalidate on metadata
		// changes instead of allowing a recycled inode to inherit a context.
		clock = stat.Ctime
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", stat.Dev_major, stat.Dev_minor, stat.Ino, clock.Sec, clock.Nsec), nil
}
