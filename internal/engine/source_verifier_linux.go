package engine

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

type sourceTraversal struct {
	remaining int
}

func sourceHandle(fd int, name string) *os.File {
	// #nosec G115 -- A successful open returns a nonnegative descriptor.
	return os.NewFile(uintptr(fd), name)
}

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	if unix.Fstatfs(fd, &st) != nil {
		return false
	}
	switch st.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	}
	return false
}

func (t *sourceTree) read(ctx context.Context, f *os.File, fd int, dir *unix.Stat_t, depth int) bool {
	for ctx.Err() == nil {
		names, err := f.Readdirnames(128)
		for _, name := range names {
			var st unix.Stat_t
			t.remaining--
			if t.remaining < 0 || unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Dev != dir.Dev {
				return false
			}
			t.write([]byte(name), &st, depth)
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFREG:
			case unix.S_IFDIR:
				if !t.walk(ctx, fd, name, &st, depth+1) {
					return false
				}
			default:
				return false
			}
		}
		if err != nil {
			return errors.Is(err, io.EOF)
		}
	}
	return false
}
