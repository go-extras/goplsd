package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func directoryIdentity(root *os.Root, _ fs.FileInfo) (_ string, err error) {
	file, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	raw, err := file.SyscallConn()
	if err != nil {
		return "", err
	}
	var stat unix.Statx_t
	var statErr error
	err = raw.Control(func(handle uintptr) {
		statErr = unix.Statx(int(handle), "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_INO|unix.STATX_BTIME, &stat)
	})
	if err := errors.Join(err, statErr); err != nil {
		return "", err
	}
	if stat.Mask&(unix.STATX_INO|unix.STATX_BTIME) != unix.STATX_INO|unix.STATX_BTIME {
		// An inode can be reused, and mutable ctime is not incarnation evidence.
		return "", errors.New("directory incarnation is unavailable")
	}
	return linuxDirectoryIdentity(&stat), nil
}

func linuxDirectoryIdentity(stat *unix.Statx_t) string {
	return fmt.Sprintf("%x:%x:%x:%d:%d", stat.Dev_major, stat.Dev_minor, stat.Ino, stat.Btime.Sec, stat.Btime.Nsec)
}
