package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	mcpCallTimeout  = 20 * time.Second
	mcpCloseTimeout = 5 * time.Second
	mcpMaxEventSize = 1 << 20
)

// MCPConnection owns one verified native MCP connection to a keeper session.
// Close joins its transport; the adapter also cancels it on session retirement.
// Native tool content and errors are preserved after lifecycle checks. This
// boundary does not establish workspace freshness or OS-level authentication.
type MCPConnection struct {
	adapter    *Adapter
	handle     Handle
	state      *sessionState
	session    *mcp.ClientSession
	initialize []byte
	ctx        context.Context
	cancel     context.CancelFunc
	stopRetire func() bool
	transport  *http.Transport
	done       chan struct{}
	waitErr    error
	closeOnce  sync.Once
	closeDone  chan struct{}
	closeErr   error
}

// ConnectMCP derives its route only from this epoch's owned log stream and a
// current, initialized keeper. Its first connection shares Initialize's startup
// deadline; reconnects have a new bounded budget. A successful connection is
// owned by the caller until Close or retirement, not by the startup context.
// transcript is optional, private diagnostic output; its writer must be bounded
// and nonblocking. It must not be exposed as a public error or status payload.
func (a *Adapter) ConnectMCP(parent context.Context, handle Handle, transcript io.Writer) (*MCPConnection, error) {
	a.mu.Lock()
	if err := a.checkLocked(parent, handle); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	state := a.sessions[handle.SessionID]
	if !state.ready.LSPInitialized {
		a.mu.Unlock()
		return nil, adapterError(parent, "mcp_initialize", state.identity, contract.CodeNotReady, nil)
	}
	deadline := time.Now().Add(startupTimeout)
	if !state.everMCPInitialized && !state.lazyMCP && state.startupDeadline.Before(deadline) {
		deadline = state.startupDeadline
	}
	a.mu.Unlock()
	startup, stopStartupContext := context.WithDeadline(parent, deadline)
	defer stopStartupContext()
	endpoint, err := a.Endpoint(startup, handle)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(parent))
	stopRetire := context.AfterFunc(state.ctx, cancel)
	stopStartup := context.AfterFunc(startup, cancel)
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 5 * time.Second,
		IdleConnTimeout:       5 * time.Second,
		MaxConnsPerHost:       8,
	}
	accepted := false
	defer func() {
		stopStartup()
		if !accepted {
			stopRetire()
			cancel()
			transport.CloseIdleConnections()
		}
	}()
	address, err := url.Parse(endpoint)
	if err != nil {
		return nil, adapterError(startup, "mcp_endpoint", state.identity, contract.CodeUnsupportedBackend, err)
	}
	guard := &mcpHTTPTransport{base: transport, endpoint: address, adapter: a, handle: handle, lifetime: lifetime}
	httpClient := &http.Client{
		Transport: guard,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return contract.NewError(contract.CodeUnsupportedBackend, state.identity, nil)
		},
	}
	var wire mcp.Transport = &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: httpClient, MaxEventSize: mcpMaxEventSize}
	if transcript != nil {
		wire = &mcp.LoggingTransport{Transport: wire, Writer: transcript}
	}
	release := a.executable.Release()
	client := mcp.NewClient(&mcp.Implementation{Name: "goplsd", Version: "s03"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	client.AddSendingMiddleware(validateMCPInitialize(release, state.identity))
	session, err := client.Connect(lifetime, wire, &mcp.ClientSessionOptions{ProtocolVersion: release.MCPProtocolVersion})
	if err != nil {
		if checkErr := a.Check(startup, handle); checkErr != nil {
			return nil, checkErr
		}
		return nil, adapterError(startup, "mcp_initialize", state.identity, contract.CodeBackendFailure, err)
	}
	connection := &MCPConnection{
		adapter: a, handle: handle, state: state, session: session,
		ctx: lifetime, cancel: cancel, stopRetire: stopRetire, transport: transport,
		done: make(chan struct{}), closeDone: make(chan struct{}),
	}
	// The SDK has already decoded this bounded JSON result. Keep a detached
	// representation so callers cannot mutate the SDK's negotiated capabilities.
	connection.initialize, err = json.Marshal(session.InitializeResult())
	if err != nil {
		go connection.monitor(false)
		cancel()
		return nil, errors.Join(adapterError(startup, "mcp_initialize", state.identity, contract.CodeUnsupportedBackend, err), connection.Close())
	}
	// Stop deadline propagation before publishing the connection. A callback
	// which has already fired makes this startup fail, even with a buffered reply.
	stopped := stopStartup()
	checkErr := a.publishMCP(startup, connection, endpoint, stopped)
	accepted = checkErr == nil
	go connection.monitor(accepted)
	if !accepted {
		cancel()
		return nil, errors.Join(checkErr, connection.Close())
	}
	return connection, nil
}

// publishMCP orders acceptance against both session retirement and discovery
// invalidation. Lock order is Adapter.mu then Discovery.mu; neither lock is
// held over network operations or transport cleanup.
func (a *Adapter) publishMCP(ctx context.Context, connection *MCPConnection, endpoint string, startupStopped bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.discovery.mu.Lock()
	defer a.discovery.mu.Unlock()
	handle, state := connection.handle, connection.state
	if err := a.checkLocked(ctx, handle); err != nil {
		return err
	}
	if a.sessions[handle.SessionID] != state {
		return adapterError(ctx, "mcp_initialize", state.identity, contract.CodeStaleGeneration, nil)
	}
	if !startupStopped || connection.ctx.Err() != nil {
		return adapterError(ctx, "mcp_initialize", state.identity, contract.CodeBackendFailure, nil)
	}
	current, complete, err := a.discovery.snapshotLocked()
	if err != nil {
		return adapterError(ctx, "discovery", state.identity, contract.CodeBackendFailure, err)
	}
	if !complete {
		return adapterError(ctx, "discovery", state.identity, contract.CodeNotReady, nil)
	}
	if current.MCP+"/sessions/"+handle.SessionID != endpoint {
		return adapterError(ctx, "discovery", state.identity, contract.CodeUnsupportedBackend, nil)
	}
	state.mcpConnections++
	state.everMCPInitialized = true
	state.ready.MCPInitialized = true
	return nil
}

func validateMCPInitialize(release Release, identity contract.Identity) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, request)
			if err != nil || method != "initialize" {
				return result, err
			}
			initialized, ok := result.(*mcp.InitializeResult)
			if !ok || initialized == nil || initialized.ProtocolVersion != release.MCPProtocolVersion ||
				initialized.ServerInfo == nil || initialized.ServerInfo.Name != release.MCPServerName ||
				initialized.ServerInfo.Version != release.MCPServerVersion ||
				initialized.Capabilities == nil || initialized.Capabilities.Tools == nil {
				return nil, adapterError(ctx, "mcp_initialize", identity, contract.CodeUnsupportedBackend, nil)
			}
			return result, nil
		}
	}
}

// mcpHTTPTransport confines the SDK's server-supplied SSE POST route to the
// exact keeper path. The independent transport has no ambient proxy, cookies,
// credentials, or redirects. These checks are provenance, not per-user auth.
type mcpHTTPTransport struct {
	base     *http.Transport
	endpoint *url.URL
	adapter  *Adapter
	handle   Handle
	lifetime context.Context
}

// retiredMCPRoute identifies this guard's own stale/closed-lifetime refusal or
// the cancellation cause it supplies to an admitted POST. Native RPC errors
// and independent HTTP/request failures cannot acquire this marker.
type retiredMCPRoute struct{ cause error }

func (e *retiredMCPRoute) Error() string { return e.cause.Error() }
func (e *retiredMCPRoute) Unwrap() error { return e.cause }

func (t *mcpHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	current, err := t.adapter.Endpoint(request.Context(), t.handle)
	if err != nil {
		if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeStaleGeneration {
			return nil, &retiredMCPRoute{cause: err}
		}
		return nil, err
	}
	if t.lifetime.Err() != nil {
		return nil, &retiredMCPRoute{cause: contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil)}
	}
	u := request.URL
	if current != t.endpoint.String() || u.Scheme != t.endpoint.Scheme || u.Host != t.endpoint.Host ||
		u.EscapedPath() != t.endpoint.EscapedPath() || u.User != nil || u.Opaque != "" || u.Fragment != "" ||
		(request.Host != "" && request.Host != t.endpoint.Host) ||
		request.Header.Get("Authorization") != "" || request.Header.Get("Proxy-Authorization") != "" || request.Header.Get("Cookie") != "" {
		return nil, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || request.Method != http.MethodGet && request.Method != http.MethodPost ||
		request.Method == http.MethodGet && len(query) != 0 ||
		request.Method == http.MethodPost && (len(query) != 1 || len(query["sessionid"]) != 1 || len(query.Get("sessionid")) == 0 || len(query.Get("sessionid")) > 128) {
		return nil, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	if request.Method == http.MethodPost {
		// The SDK can send best-effort cancellation notifications with a
		// detached request context. Preserve our own cancellation cause so
		// net/http can distinguish lifetime shutdown from an independent
		// request cancellation or I/O failure in the SDK's eventual Wait.
		ctx, cancel := context.WithCancelCause(request.Context())
		defer cancel(nil)
		stop := context.AfterFunc(t.lifetime, func() {
			cancel(&retiredMCPRoute{cause: context.Canceled})
		})
		defer stop()
		request = request.Clone(ctx)
	}
	if t.adapter.credential != "" {
		request = request.Clone(request.Context())
		request.Header.Set("Authorization", "Bearer "+t.adapter.credential)
	}
	response, err := t.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if request.Method == http.MethodGet && response.StatusCode >= 200 && response.StatusCode < 300 {
		contentType, _, parseErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if parseErr != nil || contentType != "text/event-stream" {
			closeErr := response.Body.Close()
			return nil, contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, closeErr)
		}
	}
	return response, nil
}

// InitializeResult returns a detached copy of the verified native result.
func (c *MCPConnection) InitializeResult() *mcp.InitializeResult {
	var result mcp.InitializeResult
	if err := json.Unmarshal(c.initialize, &result); err != nil {
		return nil // Only internally serialized, immutable JSON is retained.
	}
	return &result
}

// CallTool preserves the native result, including isError, while rejecting
// cancelled and obsolete replies. It never retries an operation automatically.
func (c *MCPConnection) CallTool(parent context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(parent, mcpCallTimeout)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	if err := c.check(parent, ctx); err != nil {
		return nil, err
	}
	// The SDK fills nil Arguments in place; retain caller ownership of params.
	if params != nil {
		copyOfParams := *params
		params = &copyOfParams
	}
	result, err := c.session.CallTool(ctx, params)
	if checkErr := c.check(parent, ctx); checkErr != nil {
		return nil, checkErr
	}
	return result, c.callError(ctx, err)
}

// ListTools preserves the native tool catalog after lifecycle validation.
func (c *MCPConnection) ListTools(parent context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	ctx, cancel := context.WithTimeout(parent, mcpCallTimeout)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	if err := c.check(parent, ctx); err != nil {
		return nil, err
	}
	result, err := c.session.ListTools(ctx, params)
	if checkErr := c.check(parent, ctx); checkErr != nil {
		return nil, checkErr
	}
	return result, c.callError(ctx, err)
}

func (c *MCPConnection) check(parent, call context.Context) error {
	if parent.Err() != nil {
		return adapterError(parent, "mcp_request", c.state.identity, contract.CodeBackendFailure, nil)
	}
	if errors.Is(call.Err(), context.DeadlineExceeded) {
		return adapterError(call, "mcp_request", c.state.identity, contract.CodeBackendFailure, nil)
	}
	c.adapter.mu.Lock()
	err := c.adapter.checkLocked(parent, c.handle)
	if err == nil && c.adapter.sessions[c.handle.SessionID] != c.state {
		err = adapterError(parent, "mcp_request", c.state.identity, contract.CodeStaleGeneration, nil)
	}
	c.adapter.mu.Unlock()
	if err != nil {
		return adapterError(parent, "mcp_request", c.state.identity, contract.CodeBackendFailure, err)
	}
	if _, err := c.adapter.Endpoint(parent, c.handle); err != nil {
		return adapterError(parent, "mcp_request", c.state.identity, contract.CodeBackendFailure, err)
	}
	// Session and discovery validation can wait for locks after a reply. The
	// caller may still be live even though this call's own budget has expired.
	if errors.Is(call.Err(), context.DeadlineExceeded) {
		return adapterError(call, "mcp_request", c.state.identity, contract.CodeBackendFailure, nil)
	}
	if c.ctx.Err() != nil {
		return adapterError(parent, "mcp_request", c.state.identity, contract.CodeBackendFailure, nil)
	}
	return nil
}

func (c *MCPConnection) callError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*jsonrpc.Error](err); ok {
		return err
	}
	return adapterError(ctx, "mcp_request", c.state.identity, contract.CodeBackendFailure, err)
}

func (c *MCPConnection) monitor(registered bool) {
	err := c.retirementError(c.session.Wait())
	c.stopRetire()
	c.cancel()
	c.transport.CloseIdleConnections()
	if registered {
		c.adapter.mu.Lock()
		c.state.mcpConnections--
		c.state.ready.MCPInitialized = c.state.mcpConnections > 0
		c.adapter.mu.Unlock()
	}
	if err != nil {
		c.waitErr = adapterError(context.WithoutCancel(c.ctx), "mcp_transport", c.state.identity, contract.CodeBackendFailure, err)
	}
	close(c.done)
}

func (c *MCPConnection) retirementError(err error) error {
	// A racing SDK cancellation notification may retain our own route refusal
	// or lifetime cancellation cause in Wait. It is expected only after this
	// keeper was retired; unrelated connection failures remain observable.
	if c.state.ctx.Err() != nil {
		for current := err; current != nil; current = errors.Unwrap(current) {
			if _, ok := current.(*retiredMCPRoute); ok {
				return nil
			}
		}
	}
	return err
}

// Wait joins transport termination. The caller must initiate Close or retire
// the keeper if it wants to stop an otherwise healthy long-lived connection.
func (c *MCPConnection) Wait() error {
	<-c.done
	return c.waitErr
}

// Close is idempotent and bounded. It first attempts SDK shutdown, then cancels
// outstanding HTTP I/O if necessary. A cleanup timeout is reported explicitly.
func (c *MCPConnection) Close() error {
	c.closeOnce.Do(func() {
		go c.close()
	})
	<-c.closeDone
	return c.closeErr
}

func (c *MCPConnection) close() {
	defer close(c.closeDone)
	joined := make(chan error, 1)
	go func() {
		err := c.retirementError(c.session.Close())
		waitErr := c.Wait()
		if err != nil {
			err = adapterError(context.WithoutCancel(c.ctx), "mcp_close", c.state.identity, contract.CodeBackendFailure, err)
		}
		joined <- errors.Join(err, waitErr)
	}()
	timer := time.NewTimer(mcpCloseTimeout)
	defer timer.Stop()
	select {
	case c.closeErr = <-joined:
	case <-timer.C:
		c.cancel()
		timer.Reset(2 * time.Second)
		failure := adapterError(context.WithoutCancel(c.ctx), "mcp_close", c.state.identity, contract.CodeTimeout, nil)
		select {
		case err := <-joined:
			c.closeErr = errors.Join(failure, err)
		case <-timer.C:
			c.closeErr = failure
		}
	}
}
