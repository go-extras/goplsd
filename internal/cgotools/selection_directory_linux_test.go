package cgotools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestCompilerDirectoryLookup(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	base := t.TempDir()
	for _, name := range []string{"left/nested", "right/nested"} {
		c.Assert(os.MkdirAll(filepath.Join(base, name), 0700), qt.IsNil)
	}
	alias := filepath.Join(base, "link")
	c.Assert(os.Symlink("left/nested", alias), qt.IsNil)
	first, second := filepath.Join(base, "left", "tree.h"), filepath.Join(base, "right", "tree.h")
	c.Assert(os.WriteFile(first, []byte("values"), 0600), qt.IsNil)
	c.Assert(os.WriteFile(second, []byte("values"), 0600), qt.IsNil)
	s := compilerSelection{lookups: map[string]lookupState{}}
	for _, name := range []string{"tree.h", "opt1.h", "opt2.h", "opt3.h", "opt4.h"} {
		st, ok := s.lookup(alias + "/../" + name)
		c.Assert(ok, qt.IsTrue)
		c.Assert(st.inode != 0, qt.Equals, name == "tree.h")
	}
	dirs := groupLookups(s.lookups)
	c.Assert(dirs, qt.HasLen, 1)
	d := &dirs[0]
	openFiles := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		c.Assert(err, qt.IsNil)
		return len(entries)
	}
	before := openFiles()
	for range 64 {
		c.Assert(d.current(ctx), qt.IsTrue)
	}
	c.Assert(openFiles() <= before, qt.IsTrue)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	c.Assert(d.current(canceled), qt.IsFalse)
	shadow := filepath.Join(base, "left", "opt4.h")
	c.Assert(os.WriteFile(shadow, nil, 0600), qt.IsNil)
	c.Assert(d.current(ctx), qt.IsFalse)
	c.Assert(os.Remove(shadow), qt.IsNil)
	c.Assert(d.current(ctx), qt.IsTrue)
	c.Assert(os.Remove(alias), qt.IsNil)
	c.Assert(d.current(ctx), qt.IsFalse)
	c.Assert(os.Symlink("right/nested", alias), qt.IsNil)
	c.Assert(d.current(ctx), qt.IsFalse)
}

func TestCompilerAbsentSearchDirectory(t *testing.T) {
	c := qt.New(t)
	dir := filepath.Join(t.TempDir(), "absent")
	s := compilerSelection{lookups: map[string]lookupState{}}
	for _, name := range []string{"x", "y", "z", "w"} {
		c.Assert(s.absent(filepath.Join(dir, name)), qt.IsTrue)
	}
	d := groupLookups(s.lookups)[0]
	c.Assert(d.current(t.Context()), qt.IsTrue)
	c.Assert(os.Mkdir(dir, 0700), qt.IsNil)
	c.Assert(d.current(t.Context()), qt.IsTrue)
	c.Assert(os.WriteFile(filepath.Join(dir, "y"), nil, 0600), qt.IsNil)
	c.Assert(d.current(t.Context()), qt.IsFalse)
}
