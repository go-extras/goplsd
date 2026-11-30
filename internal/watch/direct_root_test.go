//go:build linux || darwin

package watch

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestDirectRootProofRejectsNonfinalSymlink(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	parent := filepath.Join(base, "parent")
	root := filepath.Join(parent, "root")
	c.Assert(os.MkdirAll(root, 0o700), qt.IsNil)
	info, err := rootInfo(root)
	c.Assert(err, qt.IsNil)
	same, checked := sameDirectRoot(root, info)
	if !checked && runtime.GOOS == "linux" {
		t.Skip("filesystem or kernel requires portable root resolution")
	}
	c.Assert(checked && same, qt.IsTrue)
	alias := filepath.Join(base, "alias")
	symlink(t, parent, alias)
	same, checked = sameDirectRoot(filepath.Join(alias, "root"), info)
	c.Assert(same || checked, qt.IsFalse)
}
