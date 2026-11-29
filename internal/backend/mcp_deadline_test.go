package backend

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// mcpDelayedValidationContext remains live while pausing validation after a
// successful SDK reply. The first Err check starts delivery validation; the
// second runs under the adapter lock, after the call deadline was first checked.
// synctest advances only the owned call's timeout during that pause.
type mcpDelayedValidationContext struct {
	context.Context
	armed  atomic.Bool
	checks atomic.Int64
	paused atomic.Bool
	call   context.Context
}

func (c *mcpDelayedValidationContext) Err() error {
	if c.armed.Load() && c.checks.Add(1) == 2 {
		c.paused.Store(true)
		<-c.call.Done()
	}
	return c.Context.Err()
}

func TestMCPDeliveryRechecksCallDeadline(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
	}{
		{name: "tool result", method: "tools/call"},
		{name: "tool catalog", method: "tools/list"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				adapter, handle := mcpFixtureAdapter(t, "http://127.0.0.1:43127", "v0.24.0")
				parent := &mcpDelayedValidationContext{Context: t.Context()}
				server := mcp.NewServer(&mcp.Implementation{Name: "gopls", Version: "v1.0.0"}, nil)
				server.AddTool(&mcp.Tool{Name: "go_search", InputSchema: map[string]any{"type": "object"}},
					func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "native result"}}}, nil
					})
				client := mcp.NewClient(&mcp.Implementation{Name: "deadline-fixture", Version: "1"}, nil)
				client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
					return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
						result, err := next(ctx, method, request)
						if method == test.method && err == nil && result != nil {
							parent.call = ctx
							parent.armed.Store(true)
						}
						return result, err
					}
				})
				// Real SDK framing over an in-memory transport keeps this deadline
				// regression deterministic without a twenty-second wall-clock wait.
				clientTransport, serverTransport := mcp.NewInMemoryTransports()
				serverSession, err := server.Connect(t.Context(), serverTransport, nil)
				c.Assert(err, qt.IsNil)
				t.Cleanup(func() { c.Assert(serverSession.Close(), qt.IsNil) })
				session, err := client.Connect(t.Context(), clientTransport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
				c.Assert(err, qt.IsNil)
				t.Cleanup(func() { c.Assert(session.Close(), qt.IsNil) })
				state := adapter.sessions[handle.SessionID]
				connection := &MCPConnection{adapter: adapter, handle: handle, state: state, session: session, ctx: state.ctx}
				var hasResult bool
				if test.method == "tools/call" {
					result, callErr := connection.CallTool(parent, &mcp.CallToolParams{Name: "go_search"})
					err, hasResult = callErr, result != nil
				} else {
					result, callErr := connection.ListTools(parent, nil)
					err, hasResult = callErr, result != nil
				}
				c.Assert(parent.armed.Load(), qt.IsTrue)
				c.Assert(parent.paused.Load(), qt.IsTrue)
				c.Assert(parent.call.Err(), qt.Equals, context.DeadlineExceeded)
				c.Assert(parent.Err(), qt.IsNil)
				c.Assert(state.ctx.Err(), qt.IsNil)
				c.Assert(hasResult, qt.IsFalse)
				assertMCPCode(t, err, contract.CodeTimeout)
				c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
				failure, ok := errors.AsType[*contract.Error](err)
				c.Assert(ok, qt.IsTrue)
				c.Assert(failure.Data().Stage, qt.Equals, contract.StageBackend)
			})
		})
	}
}
