package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/synctest"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

// A client can read the entire response before the writer returns from
// Write. Keep the delivery pin live until the test lets the write finish.
type slowWriteReturn struct {
	net.Conn
	resume <-chan struct{}
}

func (s slowWriteReturn) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	<-s.resume
	return n, err
}

type boundedDeliveryBinding struct {
	Binding
	pins chan struct{}
}

func (b *boundedDeliveryBinding) PinDelivery(ctx context.Context, meta manager.Metadata) (context.Context, func(), error) {
	select {
	case b.pins <- struct{}{}:
		return ctx, func() { <-b.pins }, nil
	default:
		return nil, nil, contract.NewError(contract.CodeOverloaded, meta.Identity, nil)
	}
}

func TestRefillDeliveryWindow(t *testing.T) {
	for _, test := range []struct {
		name   string
		cancel bool
	}{{"refill", false}, {"cancel while waiting", true}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { refillWindow(t, test.cancel) })
		})
	}
}

func refillWindow(t *testing.T, cancel bool) {
	t.Helper()
	c := qt.New(t)
	left, right := net.Pipe()
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	wire := NewTransport(slowWriteReturn{left, resume}, nil)
	peer := NewTransport(right, nil)
	t.Cleanup(func() { c.Check(wire.Close(), qt.IsNil); c.Check(peer.Close(), qt.IsNil) })
	router := &testRouter{}
	lease, err := router.Attach(t.Context(), Selection{}, "test")
	c.Assert(err, qt.IsNil)
	b := &boundedDeliveryBinding{lease, make(chan struct{}, manager.DefaultOptions().MaxPendingPerClient)}
	ready := make(chan struct{})
	close(ready)
	conn := &connection{wire: wire, binding: b, ready: ready}
	request := func(id int) *mcp.ServerRequest[*mcp.CallToolParamsRaw] {
		t.Helper()
		frame := readRequest(t, wire, right, fmt.Sprintf(`{"jsonrpc":"2.0","id":"%d","method":"tools/call","params":{"name":"goplsd_references"}}`, id))
		extra, ok := frame.Extra.(*mcp.RequestExtra)
		c.Assert(ok, qt.IsTrue)
		return &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Extra: extra, Params: &mcp.CallToolParamsRaw{Name: "goplsd_references"}}
	}
	call := func(ctx context.Context, req *mcp.ServerRequest[*mcp.CallToolParamsRaw]) error {
		result, err := conn.tools(ctx, "tools/call", req)
		if err != nil {
			return err
		}
		if reply, ok := result.(*mcp.CallToolResult); !ok || reply.IsError {
			return fmt.Errorf("tool refused: %v", result)
		}
		return nil
	}
	for i := range maxCalls {
		c.Assert(call(t.Context(), request(i+1)), qt.IsNil)
	}
	c.Assert(len(b.pins), qt.Equals, maxCalls)
	id, err := jsonrpc.MakeID("1")
	c.Assert(err, qt.IsNil)
	written := make(chan error, 1)
	go func() { written <- wire.Write(t.Context(), &jsonrpc.Response{ID: id, Result: json.RawMessage(`{}`)}) }()
	_, err = peer.Read(t.Context())
	c.Assert(err, qt.IsNil)
	// The peer has seven outstanding calls. It may immediately refill
	// the window and reuse the ID whose response it just received.
	next := request(1)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	completed := make(chan error, 1)
	go func() { completed <- call(ctx, next) }()
	synctest.Wait()
	c.Assert(len(b.pins), qt.Equals, maxCalls)
	c.Assert(len(completed), qt.Equals, 0)
	if cancel {
		stop()
		synctest.Wait()
		c.Assert(len(completed), qt.Equals, 1)
		rpc, ok := errors.AsType[*jsonrpc.Error](<-completed)
		c.Assert(ok, qt.IsTrue)
		c.Assert(rpc.Code, qt.Equals, int64(-32800))
	}
	unblock()
	c.Assert(<-written, qt.IsNil)
	if !cancel {
		c.Assert(<-completed, qt.IsNil)
		c.Assert(len(b.pins), qt.Equals, maxCalls)
	}
	c.Assert(wire.Close(), qt.IsNil)
	c.Assert(len(b.pins), qt.Equals, 0)
	c.Assert(len(wire.deliverySlots), qt.Equals, 0)
}
