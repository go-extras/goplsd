package workspace

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func incarnation(path string) (string, error) {
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &stat); err != nil {
		if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
			return "", err
		}
		return "", errIncarnationUnavailable
	}
	return incarnationFromStatx(stat)
}

func incarnationFromStatx(stat unix.Statx_t) (string, error) {
	if stat.Mask&(unix.STATX_INO|unix.STATX_BTIME) != unix.STATX_INO|unix.STATX_BTIME {
		// Mutable ctime is not incarnation evidence; inode-only identity can be
		// reused after deletion. Do not claim a durable checkout in either case.
		return "", errIncarnationUnavailable
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", stat.Dev_major, stat.Dev_minor, stat.Ino, stat.Btime.Sec, stat.Btime.Nsec), nil
}
