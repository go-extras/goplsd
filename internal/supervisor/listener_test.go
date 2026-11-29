package supervisor

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestPrivateListenerReadinessRetainsFirstRealConnection(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	connections := 0
	conn, err := waitPrivateListener(ctx, make(chan struct{}), "owned-endpoint", func(context.Context, string) (net.Conn, error) {
		connections++
		if connections == 1 {
			return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
		}
		return left, nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(conn, qt.Equals, net.Conn(left))
	c.Assert(connections, qt.Equals, 2)
	proc := &process{initial: conn}
	selected, err := proc.takeConnection(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(selected, qt.Equals, conn)
	c.Assert(proc.initial, qt.IsNil)
	// The readiness transport becomes the first real protocol connection. A
	// second request must not receive that same connection or a hidden replay.
	_, err = proc.takeConnection(ctx)
	c.Assert(err, qt.IsNotNil)
}

func TestPrivateListenerReadinessRefusesAuthFailureAndStopsWithOwner(t *testing.T) {
	for _, test := range []struct {
		name string
		stop string
		err  error
		want error
	}{
		{"authentication", "", os.ErrPermission, os.ErrPermission},
		{"missing socket", "", os.ErrNotExist, os.ErrNotExist},
		{"cancelled startup", "cancel", syscall.ECONNREFUSED, context.Canceled},
		{"child exited", "exit", syscall.ECONNREFUSED, os.ErrProcessDone},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan struct{})
			calls := 0
			conn, err := waitPrivateListener(ctx, done, "owned-endpoint", func(context.Context, string) (net.Conn, error) {
				calls++
				switch test.stop {
				case "cancel":
					cancel()
				case "exit":
					close(done)
				}
				return nil, test.err
			})
			c.Assert(conn, qt.IsNil)
			c.Assert(err, qt.ErrorIs, test.want)
			c.Assert(calls, qt.Equals, 1)
		})
	}
}

func TestCancelledDemandLeavesPreparedConnectionForOtherWaiter(t *testing.T) {
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	proc := &process{initial: left}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := proc.takeConnection(ctx)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	conn, err := proc.takeConnection(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(conn, qt.Equals, net.Conn(left))
}
