//go:build unix

package gocommandguard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestChecksumFIFOIsRejectedWithoutWaitingForAWriter(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	work := filepath.Join(t.TempDir(), "go.work")
	c.Assert(unix.Mkfifo(work+".sum", 0o600), qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, cleanup, err := WorkspaceChecksumOverlay(ctx, "", []string{"GOWORK=" + work})
		if cleanup != nil {
			err = errors.Join(err, cleanup())
		}
		done <- err
	}()
	select {
	case err := <-done:
		c.Assert(err, qt.ErrorIs, safefs.ErrNotRegular)
	case <-ctx.Done():
		// Unblock the original faulty open before failing, so the regression
		// never leaves an owned reader behind when exercised against old code.
		// #nosec G304 -- This is the test-owned FIFO, opened only to release a faulty reader.
		writer, err := os.OpenFile(work+".sum", os.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			c.Check(writer.Close(), qt.IsNil)
		}
		select {
		case err := <-done:
			c.Check(err, qt.IsNotNil)
		case <-time.After(time.Second):
		}
		t.Fatal("checksum read waited for a FIFO writer")
	}
}
