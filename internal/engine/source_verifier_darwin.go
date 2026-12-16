package engine

import (
	"context"
	"os"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/watch"
)

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && unix.ByteSliceToString(st.Fstypename[:]) == "apfs"
}

// Each level owns a page across recursive visits. Reuse it for siblings.
type sourcePages struct {
	pages [maxSourceDepth][]byte
}

func (t *sourceTree) read(ctx context.Context, _ *os.File, fd int, dir *unix.Stat_t, depth int) bool {
	if t.pages[depth] == nil {
		t.pages[depth] = make([]byte, 32<<10)
	}
	return watch.VisitSourceDirectory(ctx, fd, t.pages[depth], func(name []byte, st unix.Stat_t) bool {
		t.remaining--
		if t.remaining < 0 || st.Dev != dir.Dev {
			return false
		}
		t.write(name, &st, depth)
		return st.Mode&unix.S_IFMT == unix.S_IFREG || t.walk(ctx, fd, string(name), &st, depth+1)
	})
}
