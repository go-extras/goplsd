package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

type testRouter struct {
	mu          sync.Mutex
	selections  []Selection
	clients     []string
	released    atomic.Int32
	releases    chan string
	started     chan string
	calls       atomic.Int32
	onCall      func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	pinError    error
	inactive    bool
	attachError error
}

func (r *testRouter) Attach(_ context.Context, selection Selection, clientID string) (Binding, error) {
	r.mu.Lock()
	r.selections = append(r.selections, selection)
	r.clients = append(r.clients, clientID)
	r.mu.Unlock()
	if r.attachError != nil {
		return nil, r.attachError
	}
	if r.inactive {
		return nil, nil
	}
	contextID := selection.ContextID
	if contextID == "" {
		contextID = "context-a"
	}
	return &testBinding{router: r, id: clientID, contextID: contextID, done: make(chan struct{})}, nil
}
func (*testRouter) Choices(context.Context) ([]Choice, error) {
	return []Choice{{ContextID: "context-a", Root: "/a"}, {ContextID: "context-b", Root: "/b"}}, nil
}

type testBinding struct {
	router    *testRouter
	id        string
	contextID string
	done      chan struct{}
	closed    atomic.Bool
}

func (b *testBinding) PinDelivery(ctx context.Context, _ manager.Metadata) (context.Context, func(), error) {
	return ctx, func() {}, b.router.pinError
}

func (b *testBinding) InitializeResult(context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	return &mcp.InitializeResult{ProtocolVersion: "2025-11-25", Instructions: "Exact native instruction text.\n", Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, ServerInfo: &mcp.Implementation{Name: "gopls", Version: "v0.24.0"}}, b.metadata(), nil
}
func (b *testBinding) metadata() manager.Metadata {
	return manager.Metadata{Identity: contract.Identity{ContextID: b.contextID, Generation: 3, BackendEpoch: 7}, Sequence: 4, Revision: "disk", Fresh: true, OriginClient: b.id}
}
func (b *testBinding) ListTools(context.Context, *mcp.ListToolsParams, uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "go_native", Description: "native description", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}}}, Meta: mcp.Meta{"native": "retained"}}, b.metadata(), nil
}
func (b *testBinding) CallTool(ctx context.Context, params *mcp.CallToolParams, _ uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	b.router.calls.Add(1)
	if b.router.onCall != nil {
		result, err := b.router.onCall(ctx, b, params)
		return result, b.metadata(), err
	}
	if params.Name == "go_wait" {
		b.router.started <- b.id
		select {
		case <-ctx.Done():
			return nil, b.metadata(), ctx.Err()
		case <-b.done:
			return nil, b.metadata(), contract.NewError(contract.CodeStaleGeneration, b.metadata().Identity, nil)
		}
	}
	if params.Name == "unknown" {
		return nil, b.metadata(), &jsonrpc.Error{Code: -32602, Message: "native unknown tool", Data: json.RawMessage(`{"original":true}`)}
	}
	if b.closed.Load() {
		return nil, b.metadata(), contract.NewError(contract.CodeStaleGeneration, b.metadata().Identity, nil)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.id}}, StructuredContent: map[string]any{"unchanged": true}, Meta: mcp.Meta{"native": "retained"}}, b.metadata(), nil
}
func (b *testBinding) Release() error {
	if b.closed.CompareAndSwap(false, true) {
		close(b.done)
		b.router.released.Add(1)
		if b.router.releases != nil {
			b.router.releases <- b.contextID
		}
	}
	return nil
}

func connectTest(t *testing.T, router *testRouter, selection Selection, options *mcp.ClientOptions) (*mcp.ClientSession, func()) {
	t.Helper()
	if options == nil {
		options = &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, options)
	return connectClientTest(t, router, selection, client)
}

func connectClientTest(t *testing.T, router *testRouter, selection Selection, client *mcp.Client) (*mcp.ClientSession, func()) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	left, right := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, NewTransport(left, nil), router, selection, nil) }()
	session, err := client.Connect(ctx, NewTransport(right, nil), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	var once sync.Once
	closeSession := func() {
		once.Do(func() {
			c.Check(session.Close(), qt.IsNil)
			cancel()
			c.Check(left.Close(), qt.IsNil)
			c.Check(right.Close(), qt.IsNil)
			select {
			case err := <-done:
				c.Check(err, qt.IsNil)
			case <-time.After(time.Second):
				t.Error("bridge did not join")
			}
		})
	}
	t.Cleanup(closeSession)
	return session, closeSession
}

func TestBridgeNativeSemantics(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{}
	session, _ := connectTest(t, router, Selection{Root: "/selected"}, nil)
	c.Assert(session.InitializeResult().Instructions, qt.Equals, "Exact native instruction text.\n")
	listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	c.Assert(listed.Tools, qt.HasLen, 1)
	c.Assert(listed.Tools[0].Name, qt.Equals, "go_native")
	c.Assert(listed.Meta["native"], qt.Equals, "retained")
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Arguments: map[string]any{"query": "native"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	c.Assert(result.Meta["native"], qt.Equals, "retained")
	c.Assert(result.Meta[MetadataKey], qt.IsNotNil)
	_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "unknown"})
	native, ok := errors.AsType[*jsonrpc.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(native.Code, qt.Equals, int64(-32602))
	c.Assert(native.Message, qt.Equals, "native unknown tool")
}

func TestBridgeClientCancellationIsolation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{started: make(chan string, 2)}
	one, closeOne := connectTest(t, router, Selection{Root: "/shared"}, nil)
	two, _ := connectTest(t, router, Selection{Root: "/shared"}, nil)
	waitCtx, cancel := context.WithCancel(t.Context())
	waitDone := make(chan error, 1)
	go func() { _, err := one.CallTool(waitCtx, &mcp.CallToolParams{Name: "go_wait"}); waitDone <- err }()
	select {
	case <-router.started:
	case <-time.After(time.Second):
		t.Fatal("waiting call not dispatched")
	}
	result, err := two.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	cancel()
	select {
	case err := <-waitDone:
		c.Assert(err, qt.ErrorIs, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not propagate")
	}
	closeOne()
	result, err = two.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	c.Assert(router.released.Load(), qt.Equals, int32(1))
	router.mu.Lock()
	defer router.mu.Unlock()
	c.Assert(router.clients, qt.HasLen, 2)
	c.Assert(router.clients[0], qt.Not(qt.Equals), router.clients[1])
}

func TestBridgeInactiveAndMultiCatalog(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		multi bool
		count int
	}{{"inactive", false, 0}, {"explicit multi", true, 2}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			session, _ := connectTest(t, &testRouter{inactive: true}, Selection{CWD: "/non-go", Multi: test.multi}, nil)
			listed, err := session.ListTools(t.Context(), nil)
			c.Assert(err, qt.IsNil)
			c.Assert(listed.Tools, qt.HasLen, test.count)
			c.Assert(session.InitializeResult().Instructions, qt.Equals, "")
		})
	}
}

func TestTransportAdmissionAndCancellation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	transport := NewTransport(left, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for i := range maxCalls {
		id, err := jsonrpc.MakeID(strconv.Itoa(i))
		c.Assert(err, qt.IsNil)
		data, err := jsonrpc.EncodeMessage(&jsonrpc.Request{ID: id, Method: "tools/call", Params: json.RawMessage(`{"name":"slow"}`)})
		c.Assert(err, qt.IsNil)
		written := make(chan error, 1)
		go func() { _, err := right.Write(append(data, '\n')); written <- err }()
		_, err = transport.Read(ctx)
		c.Assert(err, qt.IsNil)
		c.Assert(<-written, qt.IsNil)
	}
	oversubscribed := make(chan error, 1)
	go func() {
		_, err := right.Write([]byte("{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"tools/list\",\"params\":{}}\n"))
		oversubscribed <- err
	}()
	readDone := make(chan error, 1)
	go func() { _, err := transport.Read(ctx); readDone <- err }()
	peer := NewTransport(right, nil)
	response, err := peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	rpc, ok := response.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	c.Assert(rpc.Error, qt.IsNotNil)
	c.Assert(<-oversubscribed, qt.IsNil)
	c.Assert(left.Close(), qt.IsNil)
	select {
	case err := <-readDone:
		c.Assert(err, qt.IsNotNil)
	case <-time.After(time.Second):
		t.Fatal("reader did not stop")
	}
}

func TestIndexedCallsJoinOneTransportCohort(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	wire := NewTransport(left, nil)
	wire.enableCallCohorts(20 * time.Millisecond)
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(right, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"one\"}}\n"+
			"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"two\"}}\n")
		written <- err
	}()
	firstMessage, err := wire.Read(t.Context())
	c.Assert(err, qt.IsNil)
	secondMessage, err := wire.Read(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	first, ok := firstMessage.(*jsonrpc.Request)
	c.Assert(ok, qt.IsTrue)
	second, ok := secondMessage.(*jsonrpc.Request)
	c.Assert(ok, qt.IsTrue)
	wire.mu.Lock()
	firstCohort := wire.pending[first.ID].cohort
	secondCohort := wire.pending[second.ID].cohort
	wire.mu.Unlock()
	c.Assert(firstCohort, qt.IsNotNil)
	c.Assert(secondCohort, qt.Equals, firstCohort)
	extra, ok := first.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	firstRequest := &mcp.ServerRequest[*mcp.ListToolsParams]{Extra: extra}
	firstContext, err := wire.waitCallCohort(t.Context(), firstRequest)
	c.Assert(err, qt.IsNil)
	select {
	case <-secondCohort.ready:
	default:
		t.Fatal("transport cohort did not release all simultaneous calls")
	}
	extra, ok = second.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	secondRequest := &mcp.ServerRequest[*mcp.ListToolsParams]{Extra: extra}
	secondContext, err := wire.waitCallCohort(t.Context(), secondRequest)
	c.Assert(err, qt.IsNil)
	started, release := make(chan struct{}), make(chan struct{})
	var checks atomic.Int32
	check := func(context.Context) error {
		if checks.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}
	checked := make(chan error, 2)
	go func() { checked <- ShareCallCohortCheck(firstContext, check) }()
	<-started
	go func() { checked <- ShareCallCohortCheck(secondContext, check) }()
	close(release)
	c.Assert(<-checked, qt.IsNil)
	c.Assert(<-checked, qt.IsNil)
	c.Assert(checks.Load(), qt.Equals, int32(1))
}

func TestTransportDeliveryPin(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		cancel bool
	}{{"consumed", false}, {"cancelled while blocked", true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			left, right := net.Pipe()
			t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
			observed := &deliveryWriteConn{Conn: left, entered: make(chan struct{}), interrupted: make(chan struct{})}
			wire := NewTransport(observed, nil)
			sent := make(chan error, 1)
			go func() {
				_, err := io.WriteString(right, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n")
				sent <- err
			}()
			msg, err := wire.Read(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(<-sent, qt.IsNil)
			incoming, ok := msg.(*jsonrpc.Request)
			c.Assert(ok, qt.IsTrue)
			extra, ok := incoming.Extra.(*mcp.RequestExtra)
			c.Assert(ok, qt.IsTrue)
			request := &mcp.ServerRequest[*mcp.ListToolsParams]{Extra: extra}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var releases atomic.Int32
			c.Assert(wire.pin(request, ctx, func() { releases.Add(1) }), qt.IsNil)
			written := make(chan error, 1)
			go func() {
				written <- wire.Write(t.Context(), &jsonrpc.Response{ID: incoming.ID, Result: json.RawMessage(`{"tools":[]}`)})
			}()
			c.Assert(releases.Load(), qt.Equals, int32(0))
			if test.cancel {
				waitForWritePoint(t, observed.entered, written)
				cancel()
				select {
				case <-observed.interrupted:
				case <-time.After(time.Second):
					t.Fatal("cancellation did not interrupt the active write deadline")
				}
				select {
				case err := <-written:
					c.Assert(err, qt.IsNotNil)
				case <-time.After(time.Second):
					t.Fatal("cancelled delivery did not stop")
				}
			} else {
				peer := NewTransport(right, nil)
				_, err := peer.Read(t.Context())
				c.Assert(err, qt.IsNil)
				c.Assert(<-written, qt.IsNil)
			}
			c.Assert(releases.Load(), qt.Equals, int32(1))
			c.Assert(wire.Close(), qt.IsNil)
			c.Assert(releases.Load(), qt.Equals, int32(1))
		})
	}
}

func TestMinimumSequence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		value any
		want  uint64
		valid bool
	}{{"integer", 4, 4, true}, {"decoded number", float64(5), 5, true}, {"zero", 0, 0, true}, {"negative", -1, 0, false}, {"fraction", 1.5, 0, false}, {"string", "4", 0, false}, {"precision", uint64(1 << 53), 0, false}, {"null", nil, 0, false}, {"raw null", json.RawMessage(`null`), 0, false}, {"typed null", (*uint64)(nil), 0, false}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			sequence, err := minimumSequence(mcp.Meta{MinimumSequenceKey: test.value})
			c.Assert(sequence, qt.Equals, test.want)
			c.Assert(err == nil, qt.Equals, test.valid)
		})
	}
}
