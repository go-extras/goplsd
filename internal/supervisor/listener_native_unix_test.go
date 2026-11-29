//go:build linux || darwin

package supervisor

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/localipc"
)

func TestPrivateListenerWaitsForListenAfterSocketInodeAppears(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	directory, err := os.MkdirTemp(parent, "gpd-ready-")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(directory), qt.IsNil) })
	c.Assert(localipc.Prepare(directory), qt.IsNil)
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil && (errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAFNOSUPPORT)) && os.Getenv("GOPLSD_REQUIRE_PRIVATE_IPC") != "1" {
		t.Skip("executor forbids AF_UNIX; native CI must execute listener readiness")
	}
	c.Assert(err, qt.IsNil)
	unix.CloseOnExec(fd)
	t.Cleanup(func() { c.Check(unix.Close(fd), qt.IsNil) })
	path := filepath.Join(directory, "lsp.sock")
	c.Assert(unix.Bind(fd, &unix.SockaddrUnix{Name: path}), qt.IsNil)
	c.Assert(localipc.SecureSocket(path), qt.IsNil)
	_, err = os.Lstat(path)
	c.Assert(err, qt.IsNil) // The old publication gate is satisfied at bind.
	attempted := make(chan struct{})
	var observed sync.Once
	type outcome struct {
		conn net.Conn
		err  error
	}
	result := make(chan outcome, 1)
	go func() {
		conn, err := waitPrivateListener(ctx, make(chan struct{}), path, func(ctx context.Context, path string) (net.Conn, error) {
			conn, err := localipc.Dial(ctx, path)
			if listenerPending(err) {
				observed.Do(func() { close(attempted) })
			}
			return conn, err
		})
		result <- outcome{conn, err}
	}()
	// Wait for the actual authenticated dial to observe ECONNREFUSED. The
	// listener is deliberately not started until that ordering is established.
	select {
	case <-attempted:
	case early := <-result:
		if early.conn != nil {
			c.Check(early.conn.Close(), qt.IsNil)
		}
		t.Fatalf("bound socket was unexpectedly ready: %v", early.err)
	case <-ctx.Done():
		t.Fatal("bound socket refusal was not observed", ctx.Err())
	}
	c.Assert(unix.Listen(fd, 1), qt.IsNil)
	select {
	case completed := <-result:
		c.Assert(completed.err, qt.IsNil)
		c.Assert(completed.conn.Close(), qt.IsNil)
	case <-ctx.Done():
		t.Fatal("listening socket never became ready", ctx.Err())
	}
}
