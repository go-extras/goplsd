package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

type testRouter struct {
	mu           sync.Mutex
	selections   []Selection
	clients      []string
	released     atomic.Int32
	releases     chan string
	started      chan string
	calls        atomic.Int32
	initializing atomic.Int32
	onInitialize func(context.Context) error
	onAttach     func(context.Context, Selection) error
	onCall       func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	onList       func(minimum uint64) error
	bindingCheck func(context.Context) error
	pinError     error
	onPin        func() error
	inactive     bool
	attachError  error
	otherBuilds  func(ctx context.Context, tool string, result *mcp.CallToolResult) (OtherBuilds, error)
}

func (r *testRouter) Attach(ctx context.Context, selection Selection, clientID string) (Binding, error) {
	if r.onAttach != nil {
		if err := r.onAttach(ctx, selection); err != nil {
			return nil, err
		}
	}
	return r.attach(selection, clientID)
}
func (r *testRouter) AttachInitialization(ctx context.Context, selection Selection, clientID string) (Binding, error) {
	r.initializing.Add(1)
	if r.onInitialize != nil {
		if err := r.onInitialize(ctx); err != nil {
			return nil, err
		}
	}
	return r.attach(selection, clientID)
}
func (r *testRouter) attach(selection Selection, clientID string) (Binding, error) {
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
func (*testRouter) Choices(_ context.Context, path string) ([]Choice, error) {
	if path != "" {
		return []Choice{{ContextID: "context-b", Root: path}}, nil
	}
	return []Choice{{ContextID: "context-a", Root: "/a"}, {ContextID: "context-b", Root: "/b"}}, nil
}

type testBinding struct {
	router    *testRouter
	id        string
	contextID string
	done      chan struct{}
	closed    atomic.Bool
}

func (b *testBinding) OtherBuilds(ctx context.Context, _ manager.Metadata, tool string, _ json.RawMessage, result *mcp.CallToolResult) (OtherBuilds, error) {
	if b.router.otherBuilds == nil {
		return OtherBuilds{}, nil
	}
	return b.router.otherBuilds(ctx, tool, result)
}

func (b *testBinding) PinDelivery(ctx context.Context, _ manager.Metadata) (context.Context, func(), error) {
	if b.router.onPin != nil {
		return ctx, func() {}, b.router.onPin()
	}
	return ctx, func() {}, b.router.pinError
}

func (b *testBinding) InitializeResult(context.Context) (*mcp.InitializeResult, manager.Metadata, error) {
	return &mcp.InitializeResult{ProtocolVersion: "2025-11-25", Instructions: "Exact native instruction text.\n", Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}, ServerInfo: &mcp.Implementation{Name: "gopls", Version: "v0.24.0"}}, b.metadata(), nil
}
func (b *testBinding) metadata() manager.Metadata {
	return manager.Metadata{Identity: contract.Identity{ContextID: b.contextID, Generation: 3, BackendEpoch: 7}, Sequence: 4, Revision: "disk", Fresh: true, OriginClient: b.id}
}
func (b *testBinding) ListTools(_ context.Context, _ *mcp.ListToolsParams, minimum uint64) (*mcp.ListToolsResult, manager.Metadata, error) {
	if b.router.onList != nil {
		if err := b.router.onList(minimum); err != nil {
			return nil, b.metadata(), err
		}
	}
	return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "go_native", Description: "native description", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}}}, Meta: mcp.Meta{"native": "retained"}}, b.metadata(), nil
}
func (b *testBinding) CallTool(ctx context.Context, params *mcp.CallToolParams, _ uint64) (*mcp.CallToolResult, manager.Metadata, error) {
	b.router.calls.Add(1)
	if b.router.bindingCheck != nil {
		if err := ShareCallCohortCheck(ctx, b.router.bindingCheck); err != nil {
			return nil, b.metadata(), err
		}
	}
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
	return connectClientTestWithServerTransport(t, router, selection, client, nil)
}

func connectClientTestWithServerTransport(t *testing.T, router *testRouter, selection Selection, client *mcp.Client,
	prepare func(*Transport),
) (*mcp.ClientSession, func()) {
	return connectClientTestWithLimits(t, router, selection, client, prepare, 30*time.Second, 2*time.Minute)
}

func connectClientTestWithLimits(t *testing.T, router *testRouter, selection Selection, client *mcp.Client,
	prepare func(*Transport), requestTimeout, initializationTimeout time.Duration,
) (*mcp.ClientSession, func()) {
	t.Helper()
	return connectClientTestWithLookup(t, router, selection, nil, client, prepare, requestTimeout, initializationTimeout)
}

func connectClientTestWithLookup(t *testing.T, router Router, selection Selection, lookup <-chan Lookup, client *mcp.Client,
	prepare func(*Transport), requestTimeout, initializationTimeout time.Duration,
) (*mcp.ClientSession, func()) {
	t.Helper()
	c := qt.New(t)
	// Resilient tests run on a fake clock, where minutes pass at once.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if selection.Resilient {
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
	}
	left, right := net.Pipe()
	serverTransport := NewTransport(left, nil)
	if prepare != nil {
		prepare(serverTransport)
	}
	done := make(chan error, 1)
	go func() {
		done <- RunWithLookup(ctx, serverTransport, router, selection, lookup, nil, requestTimeout, initializationTimeout)
	}()
	var peer mcp.Transport = NewTransport(right, nil)
	if selection.Resilient {
		// The server transport intentionally drops client-bound notifications,
		// including tools/list_changed. Use an ordinary stdio peer to see them.
		peer = &mcp.IOTransport{Reader: right, Writer: right, MaxLineLength: MaxFrame}
	}
	session, err := client.Connect(ctx, peer, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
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

func TestDeferredAttachUsesInitializationBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		requestTimeout := 20 * time.Millisecond
		initializationTimeout := time.Second
		started := make(chan time.Time, 1)
		allow := make(chan struct{})
		router := &testRouter{onInitialize: func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			started <- deadline
			select {
			case <-allow:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
			Capabilities: &mcp.ClientCapabilities{
				RootsV2: &mcp.RootCapabilities{}, //nolint:staticcheck // Exercise the pinned MCP 2025-11-25 deferred-roots contract.
			},
		})
		client.AddRoots(&mcp.Root{URI: "file:///deferred"}) //nolint:staticcheck // Exercise the pinned MCP 2025-11-25 deferred-roots contract.
		session, _ := connectClientTestWithLimits(t, router, Selection{Indexed: true}, client, nil,
			requestTimeout, initializationTimeout)
		select {
		case deadline := <-started:
			c.Check(deadline.IsZero(), qt.IsFalse)
			c.Check(time.Until(deadline) > 10*requestTimeout, qt.IsTrue)
		case <-time.After(time.Second):
			t.Fatal("deferred attachment did not start")
		}
		// Hold initialization past the ordinary request budget on the virtual clock.
		time.Sleep(3 * requestTimeout)
		close(allow)
		listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
		c.Assert(err, qt.IsNil)
		c.Assert(listed.Tools, qt.HasLen, 1)
	})
}

func TestIndexedInitializeTimeoutTellsAgentToRetry(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{attachError: contract.NewError(contract.CodeTimeout, contract.Identity{}, context.DeadlineExceeded)}
	left, right := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- RunWithLimits(ctx, NewTransport(left, nil), router,
			Selection{Root: "/indexed", Indexed: true}, nil, 30*time.Second, 2*time.Minute)
	}()

	peer := NewTransport(right, nil)
	initialize, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1"},"capabilities":{}}}`))
	c.Assert(err, qt.IsNil)
	c.Assert(peer.Write(ctx, initialize), qt.IsNil)
	message, err := peer.Read(ctx)
	c.Assert(err, qt.IsNil)
	response, ok := message.(*jsonrpc.Response)
	c.Assert(ok, qt.IsTrue)
	rpc, ok := errors.AsType[*jsonrpc.Error](response.Error)
	c.Assert(ok, qt.IsTrue)
	c.Assert(rpc.Code, qt.Equals, int64(-32803))
	c.Assert(rpc.Message, qt.Equals, "initial indexing exceeded the initialization time limit; retry the initialize call to continue")
	c.Assert(rpc.Data, qt.IsNotNil)
	var failure contract.Failure
	c.Assert(json.Unmarshal(rpc.Data, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, contract.CodeTimeout)
	c.Assert(failure.Message, qt.Equals, rpc.Message)
	c.Assert(failure.Retryable, qt.IsTrue)

	c.Assert(right.Close(), qt.IsNil)
	cancel()
	c.Assert(<-done, qt.IsNil)
}

func TestBridgeNativeSemantics(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{}
	session, _ := connectTest(t, router, Selection{Root: "/selected"}, nil)
	c.Assert(router.initializing.Load(), qt.Equals, int32(1))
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

func TestSerialIndexedCallsResumeCohortsForABufferedBurst(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	deadline := time.Now().Add(5 * time.Second)
	c.Assert(left.SetDeadline(deadline), qt.IsNil)
	c.Assert(right.SetDeadline(deadline), qt.IsNil)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	wire := NewTransport(left, nil)
	wire.enableCallCohorts(time.Millisecond)
	responses := bufio.NewReader(right)

	incoming := func(first, count int) []*jsonrpc.Request {
		t.Helper()
		var payload strings.Builder
		for id := first; id < first+count; id++ {
			_, _ = fmt.Fprintf(&payload, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"go_native"}}`+"\n", id)
		}
		written := make(chan error, 1)
		go func() {
			_, err := io.WriteString(right, payload.String())
			written <- err
		}()
		requests := make([]*jsonrpc.Request, 0, count)
		for range count {
			message, err := wire.Read(ctx)
			c.Assert(err, qt.IsNil)
			request, ok := message.(*jsonrpc.Request)
			c.Assert(ok, qt.IsTrue)
			requests = append(requests, request)
		}
		c.Assert(<-written, qt.IsNil)
		return requests
	}
	respond := func(request *jsonrpc.Request) {
		t.Helper()
		written := make(chan error, 1)
		go func() {
			written <- wire.Write(ctx, &jsonrpc.Response{ID: request.ID, Result: json.RawMessage(`{}`)})
		}()
		_, err := responses.ReadString('\n')
		c.Assert(err, qt.IsNil)
		c.Assert(<-written, qt.IsNil)
	}
	first := incoming(1, 1)[0]
	extra, ok := first.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	_, err := wire.waitCallCohort(ctx, &mcp.ServerRequest[*mcp.CallToolParams]{Extra: extra})
	c.Assert(err, qt.IsNil)
	respond(first)

	second := incoming(2, 1)[0]
	wire.mu.Lock()
	serialCohort := wire.pending[second.ID].cohort
	// Keep the burst's enrollment open until the maximum number of calls
	// arrives, independent of how fast the test process is scheduled.
	wire.cohortWindow = time.Hour
	wire.mu.Unlock()
	c.Assert(serialCohort, qt.IsNil)
	respond(second)

	requests := incoming(3, maxCalls)
	wire.mu.Lock()
	burst := wire.pending[requests[0].ID].cohort
	for _, request := range requests[1:] {
		c.Check(wire.pending[request.ID].cohort, qt.Equals, burst)
	}
	wire.mu.Unlock()
	c.Assert(burst, qt.IsNotNil)
	select {
	case <-burst.ready:
	default:
		t.Fatal("buffered burst did not release its cohort")
	}
}

func TestIndexedCallsJoinOneTransportCohort(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	wire := NewTransport(left, nil)
	wire.enableCallCohorts(time.Hour)
	written := make(chan error, 1)
	go func() {
		var payload strings.Builder
		for id := 1; id <= maxCalls; id++ {
			_, _ = fmt.Fprintf(&payload, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"method\":\"tools/call\",\"params\":{\"name\":\"call-%d\"}}\n", id, id)
		}
		_, err := io.WriteString(right, payload.String())
		written <- err
	}()
	messages := make([]*jsonrpc.Request, 0, maxCalls)
	for range maxCalls {
		message, err := wire.Read(t.Context())
		c.Assert(err, qt.IsNil)
		request, ok := message.(*jsonrpc.Request)
		c.Assert(ok, qt.IsTrue)
		messages = append(messages, request)
	}
	c.Assert(<-written, qt.IsNil)
	first, second := messages[0], messages[1]
	wire.mu.Lock()
	firstCohort := wire.pending[first.ID].cohort
	for _, request := range messages[1:] {
		c.Assert(wire.pending[request.ID].cohort, qt.Equals, firstCohort)
	}
	wire.mu.Unlock()
	c.Assert(firstCohort, qt.IsNotNil)
	extra, ok := first.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	firstRequest := &mcp.ServerRequest[*mcp.ListToolsParams]{Extra: extra}
	firstContext, err := wire.waitCallCohort(t.Context(), firstRequest)
	c.Assert(err, qt.IsNil)
	select {
	case <-firstCohort.ready:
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

func TestWaitCallCohortPreservesContextCause(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		code int64
	}{
		{"cancel", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx, cancel
		}, -32800},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		}, -32803},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			cohort := &callCohort{ready: make(chan struct{})}
			wire := &Transport{pending: map[jsonrpc.ID]frame{}, writeMu: &sync.Mutex{}}
			id, err := jsonrpc.MakeID("request")
			c.Assert(err, qt.IsNil)
			wire.pending[id] = frame{ticket: "ticket", cohort: cohort}
			request := &mcp.ServerRequest[*mcp.ListToolsParams]{Extra: &mcp.RequestExtra{Header: http.Header{callHeader: {"ticket"}}}}
			ctx, cancel := test.ctx()
			defer cancel()
			_, err = wire.waitCallCohort(ctx, request)
			c.Assert(err, qt.ErrorIs, ctx.Err())
			failure, ok := rpcError(err).(*jsonrpc.Error)
			c.Assert(ok, qt.IsTrue)
			c.Assert(failure.Code, qt.Equals, test.code)
		})
	}
}

func TestCallCohortFollowerRetriesCanceledLeaderCheck(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	cohort := &callCohort{checkDone: make(chan struct{})}
	leaderContext, cancelLeader := context.WithCancel(context.WithValue(t.Context(), callCohortKey{}, cohort))
	followerContext := context.WithValue(t.Context(), callCohortKey{}, cohort)
	started := make(chan struct{})
	var checks atomic.Int32
	check := func(ctx context.Context) error {
		if checks.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	leaderDone := make(chan error, 1)
	go func() { leaderDone <- ShareCallCohortCheck(leaderContext, check) }()
	<-started
	cancelLeader()
	c.Assert(<-leaderDone, qt.ErrorIs, context.Canceled)
	c.Assert(ShareCallCohortCheck(followerContext, check), qt.IsNil)
	c.Assert(checks.Load(), qt.Equals, int32(2))
}

func TestHybridBridgeSharesOnlyTheCurrentIndexCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var checks atomic.Int32
		router := &testRouter{bindingCheck: func(context.Context) error {
			checks.Add(1)
			return nil
		}}
		session, _ := connectTest(t, router, Selection{Root: "/hybrid", Hybrid: true}, nil)
		names := []string{"goplsd_definition", "goplsd_references", "goplsd_index_batch"}
		results := make(chan error, maxCalls)
		send := func(name string) {
			_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name})
			results <- err
		}

		// A full burst releases immediately, even when it mixes tool names.
		start := time.Now()
		for i := range maxCalls {
			go send(names[i%len(names)])
		}
		for range maxCalls {
			c.Assert(<-results, qt.IsNil)
		}
		c.Assert(time.Since(start), qt.Equals, time.Duration(0))
		c.Assert(checks.Load(), qt.Equals, int32(1))

		// An unrelated native call in a partial burst has its own check
		// and finishes before the navigation calls leave enrollment.
		for _, name := range names {
			go send(name)
		}
		synctest.Wait()
		c.Assert(checks.Load(), qt.Equals, int32(1))
		send("go_native")
		c.Assert(<-results, qt.IsNil)
		c.Assert(time.Since(start), qt.Equals, time.Duration(0))
		c.Assert(checks.Load(), qt.Equals, int32(2))
		for range names {
			c.Assert(<-results, qt.IsNil)
		}
		c.Assert(time.Since(start), qt.Equals, hybridCallCohortWindow)
		c.Assert(checks.Load(), qt.Equals, int32(3))
		c.Assert(int(router.calls.Load()), qt.Equals, maxCalls+len(names)+1)
	})
}

func TestIndexedBridgeRetriesBindingCheckAfterLeaderCancellation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var checks atomic.Int32
	router := &testRouter{bindingCheck: func(context.Context) error {
		if checks.Add(1) == 1 {
			return context.Canceled
		}
		return nil
	}}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"},
		&mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, _ := connectClientTestWithServerTransport(t, router, Selection{Root: "/indexed", Indexed: true}, client,
		func(wire *Transport) { wire.enableCallCohorts(time.Hour) })
	type outcome struct {
		result *mcp.CallToolResult
		err    error
	}
	outcomes := make(chan outcome, maxCalls)
	for range maxCalls {
		go func() {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
			outcomes <- outcome{result: result, err: err}
		}()
	}
	succeeded, canceled := 0, 0
	for range maxCalls {
		observed := <-outcomes
		if observed.err == nil {
			c.Assert(observed.result.IsError, qt.IsFalse)
			succeeded++
			continue
		}
		failure, ok := errors.AsType[*jsonrpc.Error](observed.err)
		c.Assert(ok, qt.IsTrue)
		c.Assert(failure.Code, qt.Equals, int64(-32800))
		canceled++
	}
	c.Assert(succeeded, qt.Equals, maxCalls-1)
	c.Assert(canceled, qt.Equals, 1)
	c.Assert(checks.Load(), qt.Equals, int32(maxCalls))
	c.Assert(router.calls.Load(), qt.Equals, int32(maxCalls))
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
			var delivered atomic.Bool
			c.Assert(wire.pin(request, ctx, func(sent bool) { releases.Add(1); delivered.Store(sent) }), qt.IsNil)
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
			c.Assert(delivered.Load(), qt.Equals, !test.cancel)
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
