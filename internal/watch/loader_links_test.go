package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestLocalMetadataLinkScope(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	options := testOptions(root)
	scan := func(prev Snapshot) Snapshot {
		t.Helper()
		next, err := ScanReuse(t.Context(), options, prev)
		c.Assert(err, qt.IsNil)
		return next
	}
	// Include enough sibling paths for cold scans to use parallel readers.
	for i := range 40 {
		write(t, filepath.Join(root, fmt.Sprintf("file%d.go", i)), "package root\n")
	}
	for _, name := range []string{"target", "alternate", "empty"} {
		c.Assert(os.Mkdir(filepath.Join(root, name), 0o700), qt.IsNil)
	}
	for _, name := range []string{"target", "alternate"} {
		write(t, filepath.Join(root, name, "item.go"), "package item\n")
	}
	link := filepath.Join(root, "first")
	symlink(t, "target", link)
	symlink(t, "target", filepath.Join(root, "second"))
	empty := filepath.Join(root, "third")
	symlink(t, "empty", empty)
	before := scan(Snapshot{})
	after := scan(before)
	c.Assert(before.GoAliases, qt.IsTrue)
	c.Assert(before.CanRetainGoMetadata(), qt.IsTrue)
	c.Assert(before.Revision, qt.Equals, after.Revision)
	c.Assert(before.SameGoLinks(after, map[string]struct{}{filepath.Join(root, "file0.go"): {}}), qt.IsTrue)
	for _, name := range []string{"first", "second", "target"} {
		changed := map[string]struct{}{filepath.Join(root, name, "item.go"): {}}
		c.Assert(before.SameGoLinks(after, changed), qt.IsFalse)
	}
	c.Assert(os.Remove(link), qt.IsNil)
	symlink(t, "alternate", link)
	moved := scan(after)
	c.Assert(after.SameGoLinks(moved, nil), qt.IsFalse)
	c.Assert(os.Remove(empty), qt.IsNil)
	symlink(t, "./empty", empty)
	indirect := scan(moved)
	c.Assert(indirect.SameFileLinks(moved), qt.IsTrue)
	c.Assert(indirect.Revision, qt.Not(qt.Equals), moved.Revision)
	c.Assert(indirect.CanRetainGoMetadata(), qt.IsFalse)
	c.Assert(indirect.SameGoLinks(moved, nil), qt.IsFalse)
}

func TestLocalMetadataUnprovenLinks(t *testing.T) {
	for _, test := range []struct{ name, path, target string }{
		{"Go file", "more.go", "source/item.go"},
		{"link chain", "other", "linked"},
		{"nested link", "source/another", "../otherdir"},
		{"indirect path", "other", "source/../otherdir"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			c.Assert(os.Mkdir(filepath.Join(root, "source"), 0o700), qt.IsNil)
			c.Assert(os.Mkdir(filepath.Join(root, "otherdir"), 0o700), qt.IsNil)
			write(t, filepath.Join(root, "source", "item.go"), "package source\n")
			symlink(t, "source", filepath.Join(root, "linked"))
			symlink(t, filepath.FromSlash(test.target), filepath.Join(root, test.path))
			s, err := Scan(t.Context(), testOptions(root))
			c.Assert(err, qt.IsNil)
			c.Assert(s.GoAliases, qt.IsTrue)
			c.Assert(s.CanRetainGoMetadata(), qt.IsFalse)
			c.Assert(s.SameGoLinks(s, nil), qt.IsFalse)
		})
	}
}
