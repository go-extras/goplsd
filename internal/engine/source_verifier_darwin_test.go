package engine

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestSourceListModuleBranches(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	const branches = 17
	file := func(i int) string {
		return filepath.Join(root, "example.org", fmt.Sprintf("owner%d", i), "m@v1.0.0", "m.go")
	}
	for i := range branches {
		name := file(i)
		c.Assert(os.MkdirAll(filepath.Dir(name), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(name, []byte("package m"), 0o600), qt.IsNil)
	}
	scan := func(limit int) ([32]byte, bool) {
		t.Helper()
		var st unix.Stat_t
		c.Assert(unix.Lstat(root, &st), qt.IsNil)
		tree := sourceTree{
			sourceTraversal: sourceTraversal{remaining: limit},
			h:               sha256.New(),
			guard:           sha256.New(),
			moduleCache:     true,
		}
		ok := tree.walk(t.Context(), unix.AT_FDCWD, root, &st, 0)
		var sum [32]byte
		tree.h.Sum(sum[:0])
		return sum, ok
	}
	const entries = 1 + 3*branches
	before, ok := scan(entries)
	c.Assert(ok, qt.IsTrue)
	for range 4 {
		again, ok := scan(entries)
		c.Assert(ok, qt.IsTrue)
		c.Assert(again, qt.Equals, before)
	}
	_, ok = scan(entries - 1)
	c.Assert(ok, qt.IsFalse)
	for _, i := range []int{0, 8, 16} {
		c.Assert(os.WriteFile(file(i), []byte("package other"), 0o600), qt.IsNil)
		after, ok := scan(entries)
		c.Assert(ok, qt.IsTrue)
		c.Assert(after, qt.Not(qt.Equals), before)
		before = after
	}
	c.Assert(os.Remove(file(8)), qt.IsNil)
	c.Assert(os.Symlink(file(1), file(8)), qt.IsNil)
	_, ok = scan(entries)
	c.Assert(ok, qt.IsFalse)
}
