package userdaemon

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestSystemdUnitFragmentOwnership(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := t.TempDir()
	owned := filepath.Join(dir, "private definition ž.service")
	other := filepath.Join(dir, "unmanaged.service")
	link := filepath.Join(dir, "systemd-link.service")
	c.Assert(os.WriteFile(owned, []byte("owned"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(other, []byte("unmanaged"), 0o600), qt.IsNil)
	c.Assert(os.Symlink(owned, link), qt.IsNil)
	c.Assert(sameUnitDefinition(link, owned), qt.IsTrue)
	c.Assert(os.Remove(link), qt.IsNil)
	c.Assert(os.Symlink(other, link), qt.IsNil)
	c.Assert(sameUnitDefinition(link, owned), qt.IsFalse)
}
