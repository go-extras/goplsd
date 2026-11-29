//go:build unix

package safefs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestFIFOOpenAndDirectoryReplacementDoNotBlock(t *testing.T) {
	for _, test := range []struct {
		name      string
		directory bool
		absolute  bool
	}{
		{"regular read", false, false}, {"child directory", true, false}, {"root directory", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			path, root := rootFixture(t)
			fifo := filepath.Join(path, "fifo")
			c.Assert(syscall.Mkfifo(fifo, 0o600), qt.IsNil)
			completed := make(chan error, 1)
			go func() {
				if !test.directory {
					_, _, err := ReadFile(t.Context(), root, "fifo", 64)
					completed <- err
					return
				}
				var opened *os.Root
				var err error
				if test.absolute {
					opened, err = OpenRoot(fifo)
				} else {
					opened, _, err = OpenDirectory(root, "fifo")
				}
				if opened != nil {
					err = errors.Join(err, opened.Close())
				}
				completed <- err
			}()
			select {
			case err := <-completed:
				c.Assert(err, qt.IsNotNil)
			case <-time.After(time.Second):
				// Unblock a regressed FIFO reader before reporting the failure.
				// #nosec G304 -- This path is the test-owned FIFO used to join its reader.
				writer, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
				c.Assert(err, qt.IsNil)
				c.Check(writer.Close(), qt.IsNil)
				c.Check(<-completed, qt.IsNotNil)
				t.Fatal("FIFO open blocked")
			}
		})
	}
}
