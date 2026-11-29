package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

type mcpWireSession struct {
	messages chan []byte
	done     chan struct{}
}

// The fixture uses real SSE/JSON-RPC framing so initialization refusals exercise
// the SDK and production HTTP confinement, rather than only result helpers.
type mcpWireFixture struct {
	server     *httptest.Server
	initialize []byte
	tools      []byte
	endpoint   string
	hook       func(string)
	mu         sync.Mutex
	sessions   map[string]*mcpWireSession
	nextID     atomic.Uint64
	requests   atomic.Int64
	wrongPath  atomic.Int64
}

func mcpFixtureBytes(t *testing.T, version, name string) []byte {
	t.Helper()
	// #nosec G304 -- Reads only repository fixtures selected by the audited release matrix and fixed test names.
	data, err := os.ReadFile(filepath.Join("testdata", version, name))
	qt.New(t).Assert(err, qt.IsNil)
	return data
}

func newMCPWireFixture(t *testing.T, version string, initialize []byte, endpoint string, hook func(string)) *mcpWireFixture {
	t.Helper()
	f := &mcpWireFixture{initialize: initialize, tools: mcpFixtureBytes(t, version, "mcp-tools.json"), endpoint: endpoint, hook: hook, sessions: make(map[string]*mcpWireSession)}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	f.endpoint = strings.ReplaceAll(f.endpoint, "{authority}", strings.TrimPrefix(f.server.URL, "http://"))
	t.Cleanup(f.server.Close)
	return f
}

func (f *mcpWireFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	if r.URL.Path != "/sessions/41" {
		f.wrongPath.Add(1)
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		f.serveEvents(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	session := f.sessions[r.URL.Query().Get("sessionid")]
	f.mu.Unlock()
	if session == nil {
		http.Error(w, "session", http.StatusNotFound)
		return
	}
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, mcpMaxEventSize)).Decode(&request); err != nil {
		http.Error(w, "JSON", http.StatusBadRequest)
		return
	}
	if f.hook != nil {
		f.hook(request.Method)
	}
	w.WriteHeader(http.StatusAccepted)
	if len(request.ID) == 0 {
		return
	}
	var result json.RawMessage
	var nativeError *jsonrpc.Error
	switch request.Method {
	case "initialize":
		result = f.initialize
	case "tools/list":
		result = f.tools
	case "tools/call":
		if request.Params.Name == "rpc-error" {
			nativeError = &jsonrpc.Error{Code: -32001, Message: "native refusal"}
		} else {
			result = json.RawMessage(`{"content":[{"type":"text","text":"native result"}],"isError":true,"_meta":{"native":"kept"}}`)
		}
	default:
		nativeError = &jsonrpc.Error{Code: -32601, Message: "method unavailable"}
	}
	data, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *jsonrpc.Error  `json:"error,omitempty"`
	}{"2.0", request.ID, result, nativeError})
	if err != nil {
		return
	}
	select {
	case session.messages <- data:
	case <-session.done:
	}
}

func (f *mcpWireFixture) serveEvents(w http.ResponseWriter, r *http.Request) {
	id := strconv.FormatUint(f.nextID.Add(1), 10)
	session := &mcpWireSession{messages: make(chan []byte, 8), done: make(chan struct{})}
	f.mu.Lock()
	f.sessions[id] = session
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.sessions, id)
		f.mu.Unlock()
		close(session.done)
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	endpoint := f.endpoint
	if endpoint == "" {
		endpoint = "/sessions/41?sessionid=" + id
	}
	if _, err := fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", endpoint); err != nil {
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case message := <-session.messages:
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", message); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
	}
}

func mcpFixtureAdapter(t *testing.T, base, version string) (*Adapter, Handle) {
	t.Helper()
	c := qt.New(t)
	release, err := LookupRelease(version)
	c.Assert(err, qt.IsNil)
	discovery, err := NewDiscovery(release)
	c.Assert(err, qt.IsNil)
	_, err = io.WriteString(discovery, mcpLogPrefix+strings.TrimPrefix(base, "http://")+"\n"+debugLogPrefix+"1\n")
	c.Assert(err, qt.IsNil)
	lifetime, cancel := context.WithCancel(context.Background())
	handle := Handle{BackendEpoch: 17, SessionID: "41"}
	state := &sessionState{
		identity: contract.Identity{ContextID: "fixture", BackendEpoch: 17, Generation: 1},
		ready:    Readiness{ProcessStarted: true, LSPInitialized: true},
		ctx:      lifetime, cancel: cancel, startupDeadline: time.Now().Add(startupTimeout),
	}
	// Executable qualification and real keeper initialization have separate
	// entry-point tests. This fixture supplies their already-established state.
	adapter := &Adapter{executable: &Executable{release: release}, epoch: 17, discovery: discovery, started: true, sessions: map[string]*sessionState{"41": state}}
	t.Cleanup(adapter.Retire)
	return adapter, handle
}

func assertMCPCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	c := qt.New(t)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, code)
}

func connectMCPFixture(t *testing.T, adapter *Adapter, handle Handle) *MCPConnection {
	t.Helper()
	c := qt.New(t)
	connection, err := adapter.ConnectMCP(t.Context(), handle, nil)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Assert(connection.Close(), qt.IsNil) })
	return connection
}

func TestMCPReleaseFixtures(t *testing.T) {
	t.Parallel()
	for _, release := range SupportedReleases() {
		t.Run(release.Version, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := newMCPWireFixture(t, release.Version, mcpFixtureBytes(t, release.Version, "mcp-initialize.json"), "", nil)
			adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, release.Version)
			connection := connectMCPFixture(t, adapter, handle)
			initialized := connection.InitializeResult()
			c.Assert(initialized.ProtocolVersion, qt.Equals, release.MCPProtocolVersion)
			c.Assert(initialized.ServerInfo, qt.DeepEquals, &mcp.Implementation{Name: "gopls", Version: "v1.0.0"})
			c.Assert(initialized.Instructions, qt.Equals, "Native fixture instructions are preserved.")
			initialized.ServerInfo.Name = "mutated"
			c.Assert(connection.InitializeResult().ServerInfo.Name, qt.Equals, "gopls")
			status, err := adapter.Status(handle)
			c.Assert(err, qt.IsNil)
			c.Assert(status, qt.Equals, Readiness{ProcessStarted: true, LSPInitialized: true, MCPInitialized: true})
			tools, err := connection.ListTools(t.Context(), nil)
			c.Assert(err, qt.IsNil)
			c.Assert(tools.Tools, qt.HasLen, 1)
			c.Assert(tools.Tools[0].Name, qt.Equals, "go_search")
			params := &mcp.CallToolParams{Name: "go_search"}
			result, err := connection.CallTool(t.Context(), params)
			c.Assert(err, qt.IsNil)
			c.Assert(params.Arguments, qt.IsNil)
			c.Assert(result.IsError, qt.IsTrue)
			c.Assert(result.Content, qt.DeepEquals, []mcp.Content{&mcp.TextContent{Text: "native result"}})
			c.Assert(result.Meta["native"], qt.Equals, "kept")
			_, err = connection.CallTool(t.Context(), &mcp.CallToolParams{Name: "rpc-error"})
			native, ok := errors.AsType[*jsonrpc.Error](err)
			c.Assert(ok, qt.IsTrue)
			c.Assert(native.Code, qt.Equals, int64(-32001))
			c.Assert(fixture.wrongPath.Load(), qt.Equals, int64(0))
		})
	}
}

func TestMCPRejectsInitializationFixtures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		result string
	}{
		{name: "null", result: `null`},
		{name: "empty", result: `{}`},
		{name: "missing protocol", result: `{"serverInfo":{"name":"gopls","version":"v1.0.0"},"capabilities":{"tools":{}}}`},
		{name: "older protocol", result: `{"protocolVersion":"2024-11-05","serverInfo":{"name":"gopls","version":"v1.0.0"},"capabilities":{"tools":{}}}`},
		{name: "missing identity", result: `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`},
		{name: "wrong service", result: `{"protocolVersion":"2025-11-25","serverInfo":{"name":"other-service","version":"v1.0.0"},"capabilities":{"tools":{}}}`},
		{name: "release is not wire version", result: `{"protocolVersion":"2025-11-25","serverInfo":{"name":"gopls","version":"v0.24.0"},"capabilities":{"tools":{}}}`},
		{name: "missing capabilities", result: `{"protocolVersion":"2025-11-25","serverInfo":{"name":"gopls","version":"v1.0.0"}}`},
		{name: "missing tools", result: `{"protocolVersion":"2025-11-25","serverInfo":{"name":"gopls","version":"v1.0.0"},"capabilities":{}}`},
		{name: "null tools", result: `{"protocolVersion":"2025-11-25","serverInfo":{"name":"gopls","version":"v1.0.0"},"capabilities":{"tools":null}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := newMCPWireFixture(t, "v0.24.0", []byte(test.result), "", nil)
			adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
			connection, err := adapter.ConnectMCP(t.Context(), handle, nil)
			c.Assert(connection, qt.IsNil)
			assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			status, err := adapter.Status(handle)
			c.Assert(err, qt.IsNil)
			c.Assert(status.MCPInitialized, qt.IsFalse)
		})
	}
}

func TestMCPConstrainedSSERoutes(t *testing.T) {
	t.Parallel()
	var escaped atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		escaped.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(other.Close)
	tests := []struct {
		name     string
		endpoint string
	}{
		{name: "another origin", endpoint: other.URL + "/sessions/41?sessionid=1"},
		{name: "another keeper", endpoint: "/sessions/42?sessionid=1"},
		{name: "debug route", endpoint: "/debug?sessionid=1"},
		{name: "encoded route", endpoint: "/sessions/%34%31?sessionid=1"},
		{name: "missing session token", endpoint: "/sessions/41"},
		{name: "foreign query", endpoint: "/sessions/41?sessionid=1&token=secret"},
		{name: "duplicate session token", endpoint: "/sessions/41?sessionid=1&sessionid=2"},
		{name: "oversized session token", endpoint: "/sessions/41?sessionid=" + strings.Repeat("a", 129)},
		{name: "credentials", endpoint: "http://user:secret@{authority}/sessions/41?sessionid=1"},
		{name: "fragment", endpoint: "/sessions/41?sessionid=1#secret"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), test.endpoint, nil)
			adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
			connection, err := adapter.ConnectMCP(t.Context(), handle, nil)
			c.Assert(connection, qt.IsNil)
			assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(fixture.requests.Load(), qt.Equals, int64(1))
			c.Assert(fixture.wrongPath.Load(), qt.Equals, int64(0))
		})
	}
	qt.New(t).Assert(escaped.Load(), qt.Equals, int64(0))
}

func TestMCPRejectsHTTPAndRedirects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		status      int
		contentType string
	}{
		{name: "HTTP success", status: http.StatusOK, contentType: "text/plain"},
		{name: "debug HTML", status: http.StatusOK, contentType: "text/html"},
		{name: "redirect", status: http.StatusTemporaryRedirect},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", test.contentType)
				w.Header().Set("Location", "/sessions/42")
				w.WriteHeader(test.status)
			}))
			t.Cleanup(server.Close)
			adapter, handle := mcpFixtureAdapter(t, server.URL, "v0.24.0")
			connection, err := adapter.ConnectMCP(t.Context(), handle, nil)
			c.Assert(connection, qt.IsNil)
			assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(requests.Load(), qt.Equals, int64(1))
		})
	}
}

func TestMCPConnectionLifetimeAndReadiness(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", nil)
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	startup, cancelStartup := context.WithCancel(t.Context())
	first, err := adapter.ConnectMCP(startup, handle, nil)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Assert(first.Close(), qt.IsNil) })
	cancelStartup()
	_, err = first.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil, qt.Commentf("completed startup must not own the retained SSE GET"))
	adapter.mu.Lock()
	adapter.sessions[handle.SessionID].startupDeadline = time.Now().Add(-time.Second)
	adapter.mu.Unlock()
	second := connectMCPFixture(t, adapter, handle)
	c.Assert(first.Close(), qt.IsNil)
	c.Assert(first.Wait(), qt.IsNil)
	status, err := adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.MCPInitialized, qt.IsTrue)
	c.Assert(second.Close(), qt.IsNil)
	status, err = adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.MCPInitialized, qt.IsFalse)
}

func TestMCPExpiredSharedStartupBudget(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", nil)
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	adapter.sessions[handle.SessionID].startupDeadline = time.Now().Add(-time.Second)
	connection, err := adapter.ConnectMCP(t.Context(), handle, nil)
	c.Assert(connection, qt.IsNil)
	assertMCPCode(t, err, contract.CodeTimeout)
	c.Assert(fixture.requests.Load(), qt.Equals, int64(0))
}

func TestMCPRequestDeadlineStage(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", nil)
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	connection := connectMCPFixture(t, adapter, handle)
	before := fixture.requests.Load()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	result, err := connection.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"})
	c.Assert(result, qt.IsNil)
	assertMCPCode(t, err, contract.CodeTimeout)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Stage, qt.Equals, contract.StageBackend)
	c.Assert(fixture.requests.Load(), qt.Equals, before)
}

func TestMCPStartupCancellationRejectsBufferedInitialization(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", func(method string) {
		if method == "initialize" {
			cancel()
		}
	})
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	connection, err := adapter.ConnectMCP(ctx, handle, nil)
	c.Assert(connection, qt.IsNil)
	assertMCPCode(t, err, contract.CodeCancelled)
	status, err := adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.MCPInitialized, qt.IsFalse)
}

func TestMCPStartupCancellationClosesUnresponsiveHTTP(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	waitContext, stopWaiting := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopWaiting()
	entered, exited := make(chan struct{}), make(chan struct{})
	stopHandler := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-r.Context().Done():
		case <-stopHandler:
		}
		close(exited)
	}))
	t.Cleanup(func() {
		close(stopHandler)
		server.Close()
	})
	adapter, handle := mcpFixtureAdapter(t, server.URL, "v0.24.0")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	outcome := make(chan error, 1)
	go func() {
		connection, err := adapter.ConnectMCP(ctx, handle, nil)
		if connection != nil {
			err = errors.Join(errors.New("unresponsive HTTP was accepted"), connection.Close())
		}
		outcome <- err
	}()
	select {
	case <-entered:
	case err := <-outcome:
		t.Fatalf("MCP startup returned before HTTP request arrived: %v", err)
	case <-waitContext.Done():
		t.Fatalf("waiting for HTTP request: %v", waitContext.Err())
	}
	cancel()
	select {
	case err := <-outcome:
		assertMCPCode(t, err, contract.CodeCancelled)
	case <-waitContext.Done():
		t.Fatalf("waiting for cancelled MCP startup: %v", waitContext.Err())
	}
	select {
	case <-exited:
	case <-waitContext.Done():
		t.Fatalf("waiting for HTTP request cancellation: %v", waitContext.Err())
	}
	c.Assert(fixtureSessionCount(adapter), qt.Equals, 0)
}

func fixtureSessionCount(adapter *Adapter) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.sessions["41"].mcpConnections
}

func TestMCPCancellationAndRetirementRejectLateResults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		retire bool
		code   contract.Code
	}{
		{name: "caller cancellation", code: contract.CodeCancelled},
		{name: "backend retirement", retire: true, code: contract.CodeStaleGeneration},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			waitContext, stopWaiting := context.WithTimeout(t.Context(), 5*time.Second)
			defer stopWaiting()
			entered, release := make(chan struct{}), make(chan struct{})
			releaseHandler := sync.OnceFunc(func() { close(release) })
			defer releaseHandler()
			fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", func(method string) {
				if method == "tools/call" {
					close(entered)
					<-release
				}
			})
			adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
			connection := connectMCPFixture(t, adapter, handle)
			callContext, cancel := context.WithCancel(t.Context())
			defer cancel()
			outcome := make(chan error, 1)
			go func() {
				result, err := connection.CallTool(callContext, &mcp.CallToolParams{Name: "go_search"})
				if result != nil {
					err = errors.New("late native result escaped lifecycle checks")
				}
				outcome <- err
			}()
			select {
			case <-entered:
			case err := <-outcome:
				t.Fatalf("tool call returned before dispatch: %v", err)
			case <-waitContext.Done():
				t.Fatalf("waiting for tool dispatch: %v", waitContext.Err())
			}
			if test.retire {
				adapter.Retire()
			} else {
				cancel()
			}
			releaseHandler()
			var err error
			select {
			case err = <-outcome:
			case <-waitContext.Done():
				t.Fatalf("waiting for cancelled tool call: %v", waitContext.Err())
			}
			assertMCPCode(t, err, test.code)
			failure, ok := errors.AsType[*contract.Error](err)
			c.Assert(ok, qt.IsTrue)
			c.Assert(failure.Data().Stage, qt.Equals, contract.StageBackend)
			if test.retire {
				_, err := connection.ListTools(t.Context(), nil)
				assertMCPCode(t, err, contract.CodeStaleGeneration)
				other, _ := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
				other.epoch = handle.BackendEpoch + 1
				other.sessions[handle.SessionID].identity.BackendEpoch = other.epoch
				_, err = other.ConnectMCP(t.Context(), handle, nil)
				assertMCPCode(t, err, contract.CodeStaleGeneration)
				fresh := connectMCPFixture(t, other, Handle{BackendEpoch: other.epoch, SessionID: handle.SessionID})
				_, err = fresh.ListTools(t.Context(), nil)
				c.Assert(err, qt.IsNil)
			}
			c.Assert(connection.Close(), qt.IsNil)
		})
	}
}

func TestMCPPreexistingCancellationAndInvalidatedDiscovery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		invalidate bool
		code       contract.Code
	}{
		{name: "cancelled before startup", code: contract.CodeCancelled},
		{name: "conflicting discovered endpoint", invalidate: true, code: contract.CodeUnsupportedBackend},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", nil)
			adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.invalidate {
				_, err := io.WriteString(adapter.StartupLog(), mcpLogPrefix+"127.0.0.1:2\n")
				assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			} else {
				cancel()
			}
			connection, err := adapter.ConnectMCP(ctx, handle, nil)
			c.Assert(connection, qt.IsNil)
			assertMCPCode(t, err, test.code)
			c.Assert(fixture.requests.Load(), qt.Equals, int64(0))
		})
	}
}

func TestMCPRetirementCleanupKeepsIndependentErrors(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	adapter, handle := mcpFixtureAdapter(t, "http://127.0.0.1:43127", "v0.24.0")
	state := adapter.sessions[handle.SessionID]
	adapter.Retire()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:43127/sessions/41", nil)
	c.Assert(err, qt.IsNil)
	guard := &mcpHTTPTransport{endpoint: request.URL, adapter: adapter, handle: handle, lifetime: state.ctx}
	_, refusal := guard.RoundTrip(request)
	assertMCPCode(t, refusal, contract.CodeStaleGeneration)
	connection := &MCPConnection{state: state}
	independent := &jsonrpc.Error{Code: -32001, Message: "independent native failure"}
	tests := []struct {
		name string
		err  error
		keep bool
	}{
		{name: "own route refusal", err: refusal},
		{name: "single wrapped route refusal", err: fmt.Errorf("transport: %w", refusal)},
		{name: "independent native failure", err: independent, keep: true},
		{name: "unrelated stale error", err: contract.NewError(contract.CodeStaleGeneration, state.identity, nil), keep: true},
		{name: "joined independent failure", err: errors.Join(refusal, independent), keep: true},
		{name: "multi wrapped independent failure", err: fmt.Errorf("%w: %w", refusal, independent), keep: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			got := connection.retirementError(test.err)
			if test.keep {
				c.Assert(got, qt.Equals, test.err)
			} else {
				c.Assert(got, qt.IsNil)
			}
		})
	}
}
