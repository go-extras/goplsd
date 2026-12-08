package watch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckoutCursorRechecksLiveChildName(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Open(root) // #nosec G304 -- root is the test's owned temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	cursors := newCheckoutDirectoryCursors()
	if cursors == nil {
		t.Skip("retained checkout cursors unavailable within the descriptor limit")
	}
	t.Cleanup(cursors.clear)
	file, _, err := openBulkDirectory(parent, "child")
	if err != nil {
		t.Fatal(err)
	}
	if !cursors.retain(child, file, false) {
		t.Fatalf("could not retain cursor: %v", file.Close())
	}
	returned, _ := cursors.take(parent, "child", child)
	if returned != file {
		t.Fatal("an unchanged child could not borrow its cursor")
	}
	if !cursors.retain(child, returned, true) {
		t.Fatal("could not park borrowed cursor")
	}
	if err := os.Rename(child, child+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child+"-old", child); err != nil {
		t.Fatal(err)
	}
	if returned, _ := cursors.take(parent, "child", child); returned != nil {
		cursors.retain(child, returned, true)
		t.Fatal("a symlink replacement retained the previous directory cursor")
	}
}
