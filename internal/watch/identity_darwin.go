package watch

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func directoryIdentity(_ *os.Root, info fs.FileInfo) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fs.ErrInvalid
	}
	return fmt.Sprintf("%x:%x:%d:%d", stat.Dev, stat.Ino, stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec), nil
}
