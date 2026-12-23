//go:build unix

package access

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// A pipe without a writer holds the reader in open, as macOS does until the
// user has decided about a volume.
func TestDirectoryThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	pipe := filepath.Join(t.TempDir(), "cache")
	c.Assert(unix.Mkfifo(pipe, 0o600), qt.IsNil)
	healthy, missing := t.TempDir(), filepath.Join(t.TempDir(), "missing")

	var prober Prober
	c.Assert(prober.Check(t.Context(), time.Minute, healthy, missing), qt.IsNil)
	blocked := prober.Check(t.Context(), 50*time.Millisecond, healthy, pipe)
	c.Assert(blocked, qt.DeepEquals, &Blocked{Path: pipe, Reason: Waiting})

	// The attempt is still running, so a second call neither waits nor starts
	// another one.
	running := func() *attempt {
		prober.mu.Lock()
		defer prober.mu.Unlock()
		return prober.running[pipe]
	}
	first := running()
	c.Assert(prober.Check(t.Context(), 50*time.Millisecond, pipe), qt.DeepEquals, blocked)
	c.Assert(running(), qt.Equals, first)

	writer, err := os.OpenFile(pipe, os.O_WRONLY, 0) // #nosec G304 -- The pipe is in this test's temporary directory.
	c.Assert(err, qt.IsNil)
	c.Assert(writer.Close(), qt.IsNil)
	<-first.done
	c.Assert(running(), qt.IsNil)
}

func TestDirectoryWithoutPermission(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	if os.Geteuid() == 0 {
		t.Skip("root can read every directory")
	}
	closed := filepath.Join(t.TempDir(), "cache")
	c.Assert(os.Mkdir(closed, 0), qt.IsNil)
	var prober Prober
	c.Assert(prober.Check(t.Context(), time.Minute, closed), qt.DeepEquals, &Blocked{Path: closed, Reason: Forbidden})
}
