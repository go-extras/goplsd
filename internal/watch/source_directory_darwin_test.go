package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestSourceDirectoryMatchesStat(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	const total = 241
	for i := range total {
		path := filepath.Join(root, fmt.Sprintf("p-%03d-δ", i))
		if i%7 == 0 {
			c.Assert(os.Mkdir(path, 0o750), qt.IsNil)
		} else {
			c.Assert(os.WriteFile(path, make([]byte, i), 0o600), qt.IsNil)
		}
	}
	visit := func(ctx context.Context, accept bool) (bool, int) {
		t.Helper()
		dir, err := os.Open(root) // #nosec G304 -- The test created this directory.
		c.Assert(err, qt.IsNil)
		fd := int(dir.Fd())
		seen := make(map[string]bool)
		ok := VisitSourceDirectory(ctx, fd, make([]byte, 8192), func(name []byte, st unix.Stat_t) bool {
			c.Assert(seen[string(name)], qt.IsFalse)
			seen[string(name)] = true
			var want unix.Stat_t
			c.Assert(unix.Fstatat(fd, string(name), &want, unix.AT_SYMLINK_NOFOLLOW), qt.IsNil)
			c.Assert(st.Dev, qt.Equals, want.Dev)
			c.Assert(st.Ino, qt.Equals, want.Ino)
			c.Assert(st.Mode, qt.Equals, want.Mode)
			c.Assert(st.Uid, qt.Equals, want.Uid)
			c.Assert(st.Gid, qt.Equals, want.Gid)
			c.Assert(st.Size, qt.Equals, want.Size)
			c.Assert(st.Mtim, qt.Equals, want.Mtim)
			c.Assert(st.Ctim, qt.Equals, want.Ctim)
			return accept
		})
		c.Assert(dir.Close(), qt.IsNil)
		return ok, len(seen)
	}
	ok, n := visit(t.Context(), true)
	c.Assert(ok, qt.IsTrue)
	c.Assert(n, qt.Equals, total)
	ok, n = visit(t.Context(), false)
	c.Assert(ok, qt.IsFalse)
	c.Assert(n, qt.Equals, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ok, n = visit(ctx, true)
	c.Assert(ok, qt.IsFalse)
	c.Assert(n, qt.Equals, 0)
	c.Assert(os.Symlink(root, filepath.Join(root, "link")), qt.IsNil)
	ok, _ = visit(t.Context(), true)
	c.Assert(ok, qt.IsFalse)
}
