package backend

import (
	"context"
	"io"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestProtocolPublicationRejectsInvalidatedDiscovery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mcp  bool
	}{
		{name: "LSP"},
		{name: "MCP", mcp: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			adapter, handle := mcpFixtureAdapter(t, "http://127.0.0.1:12345", "v0.24.0")
			state := adapter.sessions[handle.SessionID]
			state.ready.LSPInitialized = test.mcp
			endpoints, complete, err := adapter.discovery.Snapshot()
			c.Assert(err, qt.IsNil)
			c.Assert(complete, qt.IsTrue)
			endpoint, err := adapter.Endpoint(t.Context(), handle)
			c.Assert(err, qt.IsNil)

			// A successful preflight snapshot cannot authorize publication after
			// the owned log has invalidated the listeners. This is the ordering
			// previously possible between the final snapshot and Adapter.mu.
			_, err = io.WriteString(adapter.StartupLog(), mcpLogPrefix+"127.0.0.1:12346\n")
			assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			if test.mcp {
				connection := &MCPConnection{handle: handle, state: state, ctx: t.Context()}
				err = adapter.publishMCP(t.Context(), connection, endpoint, true)
			} else {
				err = adapter.publishLSP(t.Context(), handle, state, endpoints)
			}
			assertMCPCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(state.ready.LSPInitialized, qt.Equals, test.mcp)
			c.Assert(state.ready.MCPInitialized, qt.IsFalse)
			c.Assert(state.everMCPInitialized, qt.IsFalse)
			c.Assert(state.mcpConnections, qt.Equals, 0)
		})
	}
}

func TestMCPRejectsDiscoveryInvalidationDuringInitialization(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	invalidated := make(chan error, 1)
	var adapter *Adapter
	fixture := newMCPWireFixture(t, "v0.24.0", mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), "", func(method string) {
		if method == "notifications/initialized" {
			_, err := io.WriteString(adapter.StartupLog(), mcpLogPrefix+"127.0.0.1:1\n")
			invalidated <- err
		}
	})
	var handle Handle
	adapter, handle = mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	connection, err := adapter.ConnectMCP(ctx, handle, nil)
	if connection != nil {
		t.Cleanup(func() { c.Check(connection.Close(), qt.IsNil) })
	}
	c.Assert(connection, qt.IsNil)
	assertMCPCode(t, err, contract.CodeUnsupportedBackend)
	select {
	case err := <-invalidated:
		assertMCPCode(t, err, contract.CodeUnsupportedBackend)
	case <-ctx.Done():
		t.Fatal("MCP initialization did not reach the listener conflict")
	}
	status, err := adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.MCPInitialized, qt.IsFalse)
	c.Assert(adapter.sessions[handle.SessionID].mcpConnections, qt.Equals, 0)
}
