package service

import (
	"os"
	"testing"

	qt "github.com/frankban/quicktest"
)

// The image stays open without delete sharing while it is digested, so an
// upgrade cannot rename it between reading its name and opening it.
func TestRunningExecutableCannotBeRenamedWhileOpen(t *testing.T) {
	c := qt.New(t)
	self, err := os.Executable()
	c.Assert(err, qt.IsNil)
	moved := self + ".moved"
	file, err := openRunningExecutable()
	c.Assert(err, qt.IsNil)
	if err := os.Rename(self, moved); err == nil {
		c.Check(os.Rename(moved, self), qt.IsNil)
		c.Fatal("renamed the running executable while it was open")
	}
	c.Assert(file.Close(), qt.IsNil)
	// Once it is closed, the rename that the open file prevented works, so
	// the refusal above came from the open file.
	c.Assert(os.Rename(self, moved), qt.IsNil)
	c.Assert(os.Rename(moved, self), qt.IsNil)
}
