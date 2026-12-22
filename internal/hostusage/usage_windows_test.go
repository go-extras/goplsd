package hostusage

import (
	"os"
	"os/exec"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/windows"
)

// Windows keeps an exited process while any handle to it is open, for
// example the handle of a virus scanner. It has no usage then.
func TestExitedProcessHasNoUsage(t *testing.T) {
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
	// #nosec G115 -- a process identifier is a DWORD.
	kept, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(windows.CloseHandle(kept), qt.IsNil) }()
	c.Assert(Of(pid).MemoryBytes, qt.IsNotNil)

	c.Assert(stdin.Close(), qt.IsNil)
	c.Assert(child.Wait(), qt.IsNil)
	c.Assert(Of(pid), qt.Equals, Process{MemoryKind: MemoryPrivate})
}
