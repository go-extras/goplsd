//go:build linux || darwin

package hostusage

import (
	"os"
	"os/exec"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestExitedLeavesTheChildForItsOwner(t *testing.T) {
	c := qt.New(t)
	executable, err := os.Executable()
	c.Assert(err, qt.IsNil)
	// #nosec G204 -- the test starts its own binary again.
	child := exec.CommandContext(t.Context(), executable)
	child.Env = append(os.Environ(), "GOPLSD_HOSTUSAGE_CHILD=1")
	stdin, err := child.StdinPipe()
	c.Assert(err, qt.IsNil)
	c.Assert(child.Start(), qt.IsNil)
	pid := child.Process.Pid
	c.Assert(exited(pid), qt.IsFalse)
	c.Assert(stdin.Close(), qt.IsNil)
	for deadline := time.Now().Add(10 * time.Second); !exited(pid); {
		c.Assert(time.Now().Before(deadline), qt.IsTrue)
		time.Sleep(10 * time.Millisecond)
	}
	c.Assert(child.Wait(), qt.IsNil)
	c.Assert(exited(pid), qt.IsTrue)
}
