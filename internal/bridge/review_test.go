package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

type deliveryWriteConn struct {
	net.Conn
	entered       chan struct{}
	interrupted   chan struct{}
	enterOnce     sync.Once
	interruptOnce sync.Once
}

func (c *deliveryWriteConn) Write(data []byte) (int, error) {
	c.enterOnce.Do(func() { close(c.entered) })
	return c.Conn.Write(data)
}
func (c *deliveryWriteConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		c.interruptOnce.Do(func() { close(c.interrupted) })
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func waitForWritePoint(t *testing.T, reached <-chan struct{}, completed <-chan error) {
	t.Helper()
	select {
	case <-reached:
	case err := <-completed:
		t.Fatalf("writer returned before reaching the required write point: %v", err)
	case <-time.After(time.Second):
		t.Fatal("writer did not reach the required write point")
	}
}

func waitForWriteResult(t *testing.T, completed <-chan error) error {
	t.Helper()
	select {
	case err := <-completed:
		return err
	case <-time.After(time.Second):
		t.Fatal("writer did not complete promptly")
		return nil
	}
}

type observedWriterLock struct {
	mu     sync.Mutex
	queued chan struct{}
}

func (m *observedWriterLock) Lock() {
	m.queued <- struct{}{}
	m.mu.Lock()
}

func (m *observedWriterLock) Unlock() { m.mu.Unlock() }

func readRequest(t *testing.T, wire *Transport, peer net.Conn, text string) *jsonrpc.Request {
	t.Helper()
	c := qt.New(t)
	written := make(chan error, 1)
	go func() { _, err := io.WriteString(peer, text+"\n"); written <- err }()
	message, err := wire.Read(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	request, ok := message.(*jsonrpc.Request)
	c.Assert(ok, qt.IsTrue)
	return request
}

func TestCancelledResponseWaitingForWriterPreservesConnection(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	conn := &deliveryWriteConn{Conn: left, entered: make(chan struct{}), interrupted: make(chan struct{})}
	wire := NewTransport(conn, nil)
	writer := &observedWriterLock{queued: make(chan struct{}, 4)}
	wire.writeMu = writer
	first := readRequest(t, wire, right, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	second := readRequest(t, wire, right, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	extra, ok := second.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	c.Assert(wire.pin(&mcp.ServerRequest[*mcp.ListToolsParams]{Extra: extra}, t.Context(), func() {}), qt.IsNil)
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- wire.Write(t.Context(), &jsonrpc.Response{ID: first.ID, Result: json.RawMessage(`{"tools":[]}`)})
	}()
	waitForWritePoint(t, conn.entered, firstDone)
	<-writer.queued // first owns the writer lock and is blocked by the reader
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- wire.Write(t.Context(), &jsonrpc.Response{ID: second.ID, Result: json.RawMessage(`{"tools":[]}`)})
	}()
	// This signal comes from Lock itself, after any pre-lock cancellation
	// check, while response 1 still owns the serialized writer.
	waitForWritePoint(t, writer.queued, secondDone)
	readRequest(t, wire, right, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	peer := NewTransport(right, nil)
	message, err := peer.Read(t.Context())
	c.Assert(err, qt.IsNil)
	response, ok := message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(response.ID, qt.Equals, first.ID)
	c.Assert(waitForWriteResult(t, firstDone), qt.IsNil)
	c.Assert(waitForWriteResult(t, secondDone), qt.IsNil)
	third := readRequest(t, wire, right, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	go func() {
		firstDone <- wire.Write(t.Context(), &jsonrpc.Response{ID: third.ID, Result: json.RawMessage(`{"tools":[]}`)})
	}()
	message, err = peer.Read(t.Context())
	c.Assert(err, qt.IsNil)
	response, ok = message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(response.ID, qt.Equals, third.ID)
	c.Assert(waitForWriteResult(t, firstDone), qt.IsNil)
}

type partialFrameConn struct {
	net.Conn
	onWrite func()
}

func (c *partialFrameConn) Write([]byte) (int, error) {
	c.onWrite()
	return 1, io.ErrShortWrite
}

func TestPartialCancelledFrameRemainsFatal(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	conn := &partialFrameConn{Conn: left}
	wire := NewTransport(conn, nil)
	request := readRequest(t, wire, right, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	conn.onWrite = func() {
		wire.mu.Lock()
		pending := wire.pending[request.ID]
		pending.cancelled = true
		wire.pending[request.ID] = pending
		wire.mu.Unlock()
	}
	err := wire.Write(t.Context(), &jsonrpc.Response{ID: request.ID, Result: json.RawMessage(`{"tools":[]}`)})
	c.Assert(err, qt.ErrorIs, io.ErrShortWrite)
}

func TestRejectedNotificationsDoNotConsumeAdmission(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	wire := NewTransport(left, nil)
	var input bytes.Buffer
	for range maxNotifications + 1 {
		input.WriteString("{\"jsonrpc\":\"2.0\",\"method\":\"notifications/unknown\"}\n")
		input.WriteString("{\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":null}\n")
		input.WriteString("{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\",\"params\":1}\n")
	}
	input.WriteString("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n")
	written := make(chan error, 1)
	go func() { _, err := io.Copy(right, &input); written <- err }()
	message, err := wire.Read(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	request, ok := message.(*jsonrpc.Request)
	c.Assert(ok, qt.IsTrue)
	c.Assert(request.Method, qt.Equals, "tools/list")
	c.Assert(wire.notifications, qt.HasLen, 0)
	c.Assert(wire.pending, qt.HasLen, 1)
}

func TestValidNotificationAdmissionRemainsBounded(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	wire := NewTransport(left, nil)
	for range maxNotifications {
		readRequest(t, wire, right, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	}
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(right, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n")
		written <- err
	}()
	_, err := wire.Read(t.Context())
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeOverloaded)
	c.Assert(<-written, qt.IsNil)
	c.Assert(wire.notifications, qt.HasLen, maxNotifications)
}

func TestSDKRejectedCancellationNotificationsDoNotLeakAdmission(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	wire := NewTransport(left, nil)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, wire, &testRouter{}, Selection{}, nil) }()
	t.Cleanup(func() {
		cancel()
		c.Check(right.Close(), qt.IsNil)
		c.Check(left.Close(), qt.IsNil)
		c.Check(<-done, qt.IsNil)
	})
	peer := NewTransport(right, nil)
	initialize, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1"},"capabilities":{}}}`))
	c.Assert(err, qt.IsNil)
	c.Assert(peer.Write(ctx, initialize), qt.IsNil)
	_, err = peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	var input bytes.Buffer
	for range maxNotifications + 1 {
		for _, suffix := range []string{`}`, `,"params":{"requestId":true}}`, `,"params":{"requestId":[]}}`, `,"params":{"requestId":{}}}`} {
			input.WriteString(`{"jsonrpc":"2.0","method":"notifications/cancelled"` + suffix + "\n")
		}
	}
	input.WriteString("{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n")
	written := make(chan error, 1)
	go func() { _, err := io.Copy(right, &input); written <- err }()
	message, err := peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	response, ok := message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(response.Error, qt.IsNil)
	var result mcp.ListToolsResult
	c.Assert(json.Unmarshal(response.Result, &result), qt.IsNil)
	c.Assert(result.Tools, qt.HasLen, 1)
	wire.mu.Lock()
	remaining := len(wire.notifications)
	wire.mu.Unlock()
	c.Assert(remaining, qt.Equals, 0)
}

func TestOnlyQualifiedProtocolNegotiated(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{}
	left, right := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, NewTransport(left, nil), router, Selection{}, nil) }()
	t.Cleanup(func() {
		cancel()
		c.Check(right.Close(), qt.IsNil)
		c.Check(left.Close(), qt.IsNil)
		c.Check(<-done, qt.IsNil)
	})
	peer := NewTransport(right, nil)
	initialize, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"old","version":"1"},"capabilities":{}}}`))
	c.Assert(err, qt.IsNil)
	c.Assert(peer.Write(ctx, initialize), qt.IsNil)
	message, err := peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	response, ok := message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(response.Error, qt.IsNil)
	var initialized mcp.InitializeResult
	c.Assert(json.Unmarshal(response.Result, &initialized), qt.IsNil)
	c.Assert(initialized.ProtocolVersion, qt.Equals, "2025-11-25")
	request, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
	c.Assert(err, qt.IsNil)
	c.Assert(peer.Write(ctx, request), qt.IsNil)
	message, err = peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	response, ok = message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(response.Error, qt.IsNotNil)
	rpc, ok := errors.AsType[*jsonrpc.Error](response.Error)
	c.Assert(ok, qt.IsTrue)
	c.Assert(rpc.Code, qt.Equals, int64(mcp.CodeUnsupportedProtocolVersion))
}

type recordingObserver struct{ err error }

type timedOutLease struct {
	Binding
	releaseErr error
	releases   int
}

func (l *timedOutLease) Release() error {
	l.releases++
	return l.releaseErr
}

type borrowedCallBinding struct {
	Binding
	lease *timedOutLease
	calls int
}

func (b *borrowedCallBinding) CallScopedTool(context.Context, *mcp.CallToolParams, uint64) (*mcp.CallToolResult, manager.Metadata, Binding, error) {
	b.calls++
	if b.calls == 1 {
		return nil, manager.Metadata{}, b.lease, context.DeadlineExceeded
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fresh"}}}, manager.Metadata{}, nil, nil
}

func TestBorrowedTimeoutLeavesTheConnectionUsable(t *testing.T) {
	c := qt.New(t)
	router := &testRouter{}
	owner, err := router.Attach(t.Context(), Selection{}, "client")
	c.Assert(err, qt.IsNil)
	timeout := contract.NewError(contract.CodeTimeout, contract.Identity{}, errors.New("close timed out"))
	lease := &timedOutLease{releaseErr: errors.Join(timeout, io.ErrClosedPipe)}
	b := &borrowedCallBinding{Binding: owner, lease: lease}
	ready := make(chan struct{})
	close(ready)
	conn := &connection{binding: b, ready: ready}
	call := func() *mcp.CallToolResult {
		t.Helper()
		req := &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Params: &mcp.CallToolParamsRaw{Name: "go_search"}}
		r, err := conn.tools(t.Context(), "tools/call", req)
		c.Assert(err, qt.IsNil)
		res, ok := r.(*mcp.CallToolResult)
		c.Assert(ok, qt.IsTrue)
		return res
	}
	first := call()
	c.Assert(first.IsError, qt.IsTrue)
	c.Assert(first.Meta[contract.ErrorMetadataKey], qt.DeepEquals, timeout.Data())
	c.Assert(lease.releases, qt.Equals, 1)
	c.Assert(call().IsError, qt.IsFalse)
	c.Assert(b.calls, qt.Equals, 2)
	c.Assert(router.released.Load(), qt.Equals, int32(0))
	c.Assert(conn.release(), qt.ErrorIs, timeout)
	c.Assert(router.released.Load(), qt.Equals, int32(1))
	c.Assert(lease.releases, qt.Equals, 1)
}

func TestTemporaryLeaseFailureStillInvalidatesBinding(t *testing.T) {
	c := qt.New(t)
	ready := make(chan struct{})
	close(ready)
	conn := &connection{ready: ready}
	err := errors.New("could not release lease")
	conn.releaseTemporary(&timedOutLease{releaseErr: err})
	conn.releaseTemporary(&timedOutLease{releaseErr: contract.NewError(contract.CodeTimeout, contract.Identity{}, nil)})
	_, got := conn.get(t.Context())
	c.Assert(got, qt.ErrorIs, err)
}

func (o *recordingObserver) Request(_, _, _ string, _ manager.Metadata, _ time.Duration, err error) {
	o.err = err
}

func TestDeliveryPinFailuresReachObserver(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		binding bool
		code    contract.Code
	}{{"manager pin", true, contract.CodeStaleGeneration}, {"transport pin", false, contract.CodeCancelled}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			router := &testRouter{}
			if test.binding {
				router.pinError = contract.NewError(test.code, contract.Identity{}, nil)
			}
			left, right := net.Pipe()
			t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
			wire := NewTransport(left, nil)
			c.Assert(wire.Close(), qt.IsNil)
			observer := &recordingObserver{}
			ready := make(chan struct{})
			close(ready)
			binding, err := router.Attach(t.Context(), Selection{}, "client")
			c.Assert(err, qt.IsNil)
			connection := &connection{wire: wire, router: router, binding: binding, observer: observer, ready: ready}
			_, err = connection.tools(t.Context(), "tools/list", &mcp.ServerRequest[*mcp.ListToolsParams]{Params: &mcp.ListToolsParams{}, Extra: &mcp.RequestExtra{}})
			c.Assert(err, qt.IsNotNil)
			typed, ok := errors.AsType[*contract.Error](observer.err)
			c.Assert(ok, qt.IsTrue)
			c.Assert(typed.Data().Code, qt.Equals, test.code)
			c.Assert(len(wire.deliverySlots), qt.Equals, 0)
		})
	}
}

func TestOmittedMinimumSequence(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	sequence, err := minimumSequence(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(sequence, qt.Equals, uint64(0))
	c.Assert(validNotification(&jsonrpc.Request{Method: "notifications/progress", Params: json.RawMessage(strings.Repeat(" ", 1) + `null`)}), qt.IsFalse)
}
