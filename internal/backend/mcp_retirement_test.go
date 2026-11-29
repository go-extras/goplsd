package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// Pause the guard after Endpoint succeeds, without adding a production hook.
type mcpPreflightLifetime struct {
	context.Context
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (c *mcpPreflightLifetime) Err() error {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return c.Context.Err()
}

func TestMCPRetirementDuringHTTPPreflight(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		retire bool
	}{
		{name: "keeper retired", retire: true},
		{name: "connection closed without retirement"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			adapter, handle := mcpFixtureAdapter(t, "http://127.0.0.1:43127", "v0.24.0")
			state := adapter.sessions[handle.SessionID]
			ctx, cancel := context.WithCancel(state.ctx)
			defer cancel()
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			lifetime := &mcpPreflightLifetime{Context: ctx, entered: make(chan struct{}), release: gate}
			endpoint, err := url.Parse("http://127.0.0.1:43127/sessions/41")
			c.Assert(err, qt.IsNil)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.String()+"?sessionid=1", nil)
			c.Assert(err, qt.IsNil)
			guard := &mcpHTTPTransport{endpoint: endpoint, adapter: adapter, handle: handle, lifetime: lifetime}
			outcome := make(chan error, 1)
			go func() {
				_, err := guard.RoundTrip(request)
				outcome <- err
			}()
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			select {
			case <-lifetime.entered:
			case err := <-outcome:
				t.Fatalf("POST returned before lifetime preflight: %v", err)
			case <-deadline.C:
				t.Fatal("POST did not reach lifetime preflight")
			}
			if test.retire {
				adapter.RetireSession(handle)
			} else {
				cancel()
			}
			release()
			select {
			case err = <-outcome:
			case <-deadline.C:
				t.Fatal("lifetime preflight did not return")
			}
			assertMCPCode(t, err, contract.CodeBackendFailure)
			connection := &MCPConnection{state: state}
			if test.retire {
				c.Assert(connection.retirementError(err), qt.IsNil)
			} else {
				c.Assert(connection.retirementError(err), qt.Equals, err)
			}
		})
	}
}

func TestMCPRetirementCancelsAdmittedNotification(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", nil)
	entered := make(chan struct{})
	notification := make(chan struct{})
	exited := make(chan struct{})
	shutdown := make(chan struct{})
	defer close(shutdown)
	// A native call remains outstanding after its POST is accepted. Its SDK
	// cancellation notification then passes the production route guard and
	// stalls before response headers, while its detached context is still live.
	fixture.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			data, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxEventSize))
			if err != nil {
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			var request struct{ Method string }
			if err := json.Unmarshal(data, &request); err != nil {
				http.Error(w, "JSON", http.StatusBadRequest)
				return
			}
			switch request.Method {
			case "tools/call":
				w.WriteHeader(http.StatusAccepted)
				close(entered)
				return
			case "notifications/cancelled":
				close(notification)
				defer close(exited)
				select {
				case <-r.Context().Done():
				case <-shutdown:
				}
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
		}
		fixture.serve(w, r)
	})
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	connection := connectMCPFixture(t, adapter, handle)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	outcome := make(chan error, 1)
	go func() {
		_, err := connection.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"})
		outcome <- err
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	select {
	case <-entered:
	case err := <-outcome:
		t.Fatalf("call returned before dispatch: %v", err)
	case <-deadline.C:
		t.Fatal("call was not dispatched")
	}
	cancel()
	select {
	case <-notification:
	case <-deadline.C:
		t.Fatal("SDK cancellation notification was not dispatched")
	}
	adapter.RetireSession(handle)
	select {
	case <-exited:
	case <-deadline.C:
		t.Fatal("retirement did not cancel the admitted notification")
	}
	select {
	case err := <-outcome:
		assertMCPCode(t, err, contract.CodeCancelled)
	case <-deadline.C:
		t.Fatal("cancelled call did not return")
	}
	select {
	case <-connection.done:
		c.Check(connection.Wait(), qt.IsNil)
	case <-deadline.C:
		t.Fatal("retired MCP connection did not terminate")
	}
	c.Check(connection.Close(), qt.IsNil)
}

func TestMCPRetirementKeepsIndependentHTTPErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		cancel bool
	}{
		{name: "caller cancellation", cancel: true},
		{name: "HTTP connection failure"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			entered := make(chan struct{})
			shutdown := make(chan struct{})
			failHTTP := make(chan struct{})
			defer close(shutdown)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(entered)
				select {
				case <-r.Context().Done():
				case <-shutdown:
				case <-failHTTP:
					panic(http.ErrAbortHandler)
				}
			}))
			t.Cleanup(server.Close)
			adapter, handle := mcpFixtureAdapter(t, server.URL, "v0.24.0")
			state := adapter.sessions[handle.SessionID]
			endpoint, err := url.Parse(server.URL + "/sessions/41")
			c.Assert(err, qt.IsNil)
			transport := &http.Transport{ResponseHeaderTimeout: 5 * time.Second}
			t.Cleanup(transport.CloseIdleConnections)
			guard := &mcpHTTPTransport{base: transport, endpoint: endpoint, adapter: adapter, handle: handle, lifetime: state.ctx}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String()+"?sessionid=1", nil)
			c.Assert(err, qt.IsNil)
			outcome := make(chan error, 1)
			go func() {
				response, err := guard.RoundTrip(request)
				if response != nil {
					err = errors.Join(err, response.Body.Close())
				}
				outcome <- err
			}()
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			select {
			case <-entered:
			case err := <-outcome:
				t.Fatalf("POST returned before dispatch: %v", err)
			case <-deadline.C:
				t.Fatal("POST was not dispatched")
			}
			if test.cancel {
				cancel()
			} else {
				close(failHTTP)
			}
			select {
			case err = <-outcome:
			case <-deadline.C:
				t.Fatal("independent failure did not stop the POST")
			}
			c.Assert(err, qt.IsNotNil)
			c.Assert(errors.Is(err, context.Canceled), qt.Equals, test.cancel)
			adapter.RetireSession(handle)
			connection := &MCPConnection{state: state}
			c.Assert(connection.retirementError(err), qt.Equals, err)
		})
	}
}
