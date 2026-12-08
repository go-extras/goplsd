package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

// A write that fails after part of a frame reached the peer must close the
// stream: a frame queued behind it would otherwise be appended to the cut one.
func TestCutFrameClosesTransport(t *testing.T) {
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() {
		c.Check(left.Close(), qt.IsNil)
		c.Check(right.Close(), qt.IsNil)
	})
	transport := NewTransport(left, nil)
	large := append([]byte(`{"jsonrpc":"2.0","method":"large","params":"`), bytes.Repeat([]byte("x"), 1<<16)...)
	large = append(large, []byte(`"}`)...)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- transport.writeFrame(ctx, nil, large) }()
	prefix := make([]byte, 1024)
	_, err := io.ReadFull(right, prefix)
	c.Assert(err, qt.IsNil)
	c.Assert(<-first, qt.IsNotNil, qt.Commentf("the peer stopped reading, so the frame cannot complete"))

	// Reading ends with the closed pipe's EOF or an error; either way only the
	// bytes delivered so far matter.
	rest := make(chan []byte, 1)
	go func() {
		var data bytes.Buffer
		_, err := data.ReadFrom(right)
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("reading the rest of the stream: %v", err)
		}
		rest <- data.Bytes()
	}()
	err = transport.writeFrame(t.Context(), nil, []byte(`{"jsonrpc":"2.0","method":"next"}`))
	c.Assert(err, qt.ErrorIs, net.ErrClosed, qt.Commentf("a frame after a cut one was written"))
	c.Assert(left.Close(), qt.IsNil)
	c.Assert(bytes.Contains(<-rest, []byte(`"next"`)), qt.IsFalse)
}
