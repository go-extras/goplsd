package editguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/windows"
)

func TestPrepareArgumentsCanonicalizesWindowsShortNames(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := filepath.Join(reviewRoot(t), "Long Checkout Directory")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	write(t, filepath.Join(root, "a.go"), "package p\n")
	write(t, filepath.Join(root, "b.go"), "package p\n")
	root, err := filepath.EvalSymlinks(root)
	c.Assert(err, qt.IsNil)
	longPath, err := windows.UTF16PtrFromString(root)
	c.Assert(err, qt.IsNil)
	length, err := windows.GetShortPathName(longPath, nil, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(length > 0, qt.IsTrue)
	buffer := make([]uint16, length)
	written, err := windows.GetShortPathName(longPath, &buffer[0], length)
	c.Assert(err, qt.IsNil)
	c.Assert(written < length, qt.IsTrue)
	shortPath := windows.UTF16ToString(buffer[:written])
	if strings.EqualFold(shortPath, root) {
		t.Skip("The Windows test volume does not create 8.3 path aliases")
	}
	resolved, err := filepath.EvalSymlinks(shortPath)
	c.Assert(err, qt.IsNil)
	c.Assert(resolved, qt.Equals, root)
	checkPreparedSelectors(t, root, shortPath)
}
