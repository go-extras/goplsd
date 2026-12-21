package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

func attachmentStatus(t *testing.T, client *mcp.ClientSession, retry bool) workspaceAttachment {
	t.Helper()
	c := qt.New(t)
	resp, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: workspaceStatusToolName, Arguments: map[string]bool{"retry": retry}})
	c.Assert(err, qt.IsNil)
	c.Assert(resp.IsError, qt.IsFalse)
	text, ok := resp.Content[0].(*mcp.TextContent)
	c.Assert(ok, qt.IsTrue)
	c.Assert(text.Text, qt.Not(qt.Contains), "secret")
	var status workspaceAttachment
	c.Assert(json.Unmarshal([]byte(text.Text), &status), qt.IsNil)
	return status
}

func TestResilientWorkspaceRecovery(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	refused := func(code contract.Code) error {
		return contract.NewError(code, contract.Identity{}, errors.New("secret backend diagnostic"))
	}
	var attempts atomic.Int32
	r := &testRouter{
		onInitialize: func(context.Context) error { return refused(contract.CodeWorkspaceChecksumMissing) },
		onAttach: func(_ context.Context, s Selection) error {
			if s.ContextID == "context-b" {
				return nil
			}
			if s.Root != "/a" || s.Profile != "profile-a" {
				return refused(contract.CodeInvalidConfiguration)
			}
			if attempts.Add(1) == 1 {
				return refused(contract.CodeModuleInputsUnavailable)
			}
			return nil
		},
	}
	changed := make(chan struct{}, 2)
	session, closeSession := connectTest(t, r, Selection{Multi: true, Resilient: true, Root: "/a", Profile: "profile-a"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
	})
	c.Assert(session.InitializeResult().Instructions, qt.Contains, workspaceStatusToolName)
	c.Assert(session.InitializeResult().Capabilities.Tools.ListChanged, qt.IsTrue)
	listed, err := session.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(listed.Tools, qt.HasLen, 3)
	c.Assert(listed.Tools[2].Name, qt.Equals, workspaceStatusToolName)
	first := attachmentStatus(t, session, false)
	c.Assert(first.State, qt.Equals, "degraded")
	c.Assert(first.Failure.Code, qt.Equals, contract.CodeWorkspaceChecksumMissing)
	c.Assert(first.NextStep, qt.Contains, "go.work.sum")
	for _, params := range []*mcp.CallToolParams{
		{Name: "goplsd_contexts", Arguments: map[string]any{}},
		{Name: "goplsd_dispatch", Arguments: map[string]any{"contextId": "context-b", "tool": "go_native", "arguments": map[string]any{}}},
	} {
		response, err := session.CallTool(t.Context(), params)
		c.Assert(err, qt.IsNil)
		c.Assert(response.IsError, qt.IsFalse)
	}
	_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
	c.Assert(err, qt.IsNotNil)
	c.Assert(r.calls.Load(), qt.Equals, int32(1))
	for _, args := range []map[string]any{{"retry": "true"}, {"root": "/b", "retry": true}, {"contextId": "context-b"}} {
		invalid, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: workspaceStatusToolName, Arguments: args})
		c.Assert(err, qt.IsNil)
		c.Assert(invalid.IsError, qt.IsTrue)
	}
	c.Assert(attempts.Load(), qt.Equals, int32(0))
	failed := attachmentStatus(t, session, true)
	c.Assert(failed.Failure.Code, qt.Equals, contract.CodeModuleInputsUnavailable)
	c.Assert(failed.NextStep, qt.Contains, "GOMODCACHE")
	recovered := attachmentStatus(t, session, true)
	c.Assert(recovered.State, qt.Equals, "attached")
	c.Assert(recovered.ContextID, qt.Equals, "context-a")
	c.Assert(recovered.Failure, qt.IsNil)
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("no tools/list_changed notification")
	}
	listed, err = session.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(listed.Tools, qt.HasLen, 4)
	c.Assert(listed.Tools[0].Name, qt.Equals, "go_native")
	c.Assert(attachmentStatus(t, session, true), qt.DeepEquals, recovered)
	c.Assert(attempts.Load(), qt.Equals, int32(2))
	c.Assert(r.initializing.Load(), qt.Equals, int32(1))
	closeSession()
	c.Assert(r.released.Load(), qt.Equals, int32(2))
}

func TestResilientWorkspaceStartupDeadline(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name        string
		lateBinding bool
		released    int32
	}{
		{name: "canceled load"},
		{name: "late binding", lateBinding: true, released: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := &testRouter{onInitialize: func(ctx context.Context) error {
					<-ctx.Done()
					if row.lateBinding {
						return nil
					}
					return ctx.Err()
				}}
				client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				start := time.Now()
				session, closeSession := connectClientTestWithLimits(t, router,
					Selection{Root: "/a", Multi: true, Resilient: true}, client, nil, time.Second, time.Second)
				c.Assert(time.Since(start), qt.Equals, time.Second/2)
				synctest.Wait()
				c.Assert(router.released.Load(), qt.Equals, row.released)
				tools, err := session.ListTools(t.Context(), nil)
				c.Assert(err, qt.IsNil)
				c.Assert(tools.Tools, qt.HasLen, 3)
				status := attachmentStatus(t, session, false)
				c.Assert(status.State, qt.Equals, "degraded")
				c.Assert(status.Failure.Code, qt.Equals, contract.CodeTimeout)
				c.Assert(status.NextStep, qt.Contains, "GOMODCACHE")
				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name: "goplsd_dispatch", Arguments: map[string]any{"contextId": "context-b", "tool": "go_native", "arguments": map[string]any{}},
				})
				c.Assert(err, qt.IsNil)
				c.Assert(res.IsError, qt.IsFalse)
				recovered := attachmentStatus(t, session, true)
				c.Assert(recovered.State, qt.Equals, "attached")
				c.Assert(recovered.ContextID, qt.Equals, "context-a")
				closeSession()
				c.Assert(router.released.Load(), qt.Equals, row.released+2)
			})
		})
	}
}

func TestResilientStartupDoesNotWaitForCleanup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{onInitialize: func(ctx context.Context) error {
			<-ctx.Done()
			// A process can take longer to exit than the handshake allows.
			time.Sleep(750 * time.Millisecond)
			return nil
		}}
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		start := time.Now()
		session, closeSession := connectClientTestWithLimits(t, router,
			Selection{Root: "/a", Multi: true, Resilient: true}, client, nil, time.Second, time.Second)
		c.Assert(time.Since(start), qt.Equals, time.Second/2)
		status := attachmentStatus(t, session, true)
		c.Assert(status.State, qt.Equals, "degraded")
		c.Assert(status.Failure.Code, qt.Equals, contract.CodeTimeout)
		c.Assert(status.NextStep, qt.Contains, "stopping")
		c.Assert(router.released.Load(), qt.Equals, int32(0))
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "goplsd_dispatch", Arguments: map[string]any{"contextId": "context-b", "tool": "go_native", "arguments": map[string]any{}},
		})
		c.Assert(err, qt.IsNil)
		c.Assert(res.IsError, qt.IsFalse)
		synctest.Wait()
		c.Assert(router.released.Load(), qt.Equals, int32(1))
		time.Sleep(750 * time.Millisecond)
		synctest.Wait()
		c.Assert(router.released.Load(), qt.Equals, int32(2))
		c.Assert(attachmentStatus(t, session, true).ContextID, qt.Equals, "context-a")
		closeSession()
		c.Assert(router.released.Load(), qt.Equals, int32(3))
	})
}

func TestResilientCloseJoinsLateStartup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{onInitialize: func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(time.Second)
			return nil
		}}
		conn := &connection{router: router, selection: Selection{Root: "/a", Multi: true, Resilient: true}}
		start := time.Now()
		_, status, err := conn.startWorkspace(t.Context(), true)
		c.Assert(err, qt.IsNil)
		c.Assert(status.Failure.Code, qt.Equals, contract.CodeTimeout)
		c.Assert(time.Since(start), qt.Equals, 30*time.Second)
		c.Assert(conn.release(), qt.IsNil)
		c.Assert(time.Since(start), qt.Equals, 31*time.Second)
		c.Assert(router.released.Load(), qt.Equals, int32(1))
		c.Assert(conn.binding, qt.IsNil)
	})
}

func TestResilientStartupRetainsRefusal(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refusal := contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
		router := &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(29 * time.Second)
			return refusal
		}}
		conn := &connection{router: router, selection: Selection{Root: "/a", Multi: true, Resilient: true}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		start := time.Now()
		_, _, err := conn.startWorkspace(ctx, true)
		c.Assert(err, qt.ErrorIs, refusal)
		c.Assert(time.Since(start), qt.Equals, 29*time.Second)
		c.Assert(ctx.Err(), qt.IsNil)
		c.Assert(conn.workspace.State, qt.Equals, "")
	})
}

func TestResilientStartupHonorsCancellation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	router := &testRouter{onInitialize: func(context.Context) error {
		cancel()
		return nil
	}}
	conn := &connection{router: router, selection: Selection{Root: "/a", Multi: true, Resilient: true}}
	_, _, err := conn.startWorkspace(ctx, true)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(conn.release(), qt.IsNil)
	c.Assert(conn.binding, qt.IsNil)
	c.Assert(conn.workspace.State, qt.Equals, "")
	c.Assert(router.released.Load(), qt.Equals, int32(1))
}

func TestResilientWorkspaceCancellation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	var attempts atomic.Int32
	r := &testRouter{
		onInitialize: func(context.Context) error {
			return contract.NewInventoryBudgetError(contract.Identity{}, errors.New("secret inventory path"))
		},
		onAttach: func(ctx context.Context, _ Selection) error {
			if attempts.Add(1) != 1 {
				return nil
			}
			close(entered)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		},
	}
	client, closeClient := connectTest(t, r, Selection{Root: "/a", Multi: true, Resilient: true}, nil)
	first := attachmentStatus(t, client, false)
	c.Assert(first.Failure.Code, qt.Equals, contract.CodeResourceExhausted)
	c.Assert(first.Failure.Message, qt.Contains, "--max-inventory-bytes")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, &mcp.CallToolParams{Name: workspaceStatusToolName, Arguments: map[string]bool{"retry": true}})
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no retry")
	}
	c.Assert(attachmentStatus(t, client, true).State, qt.Equals, "retrying")
	c.Assert(attempts.Load(), qt.Equals, int32(1))
	cancel()
	c.Assert(<-result, qt.IsNotNil)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("retry not cancelled")
	}
	deadline := time.Now().Add(2 * time.Second)
	for attachmentStatus(t, client, false).State == "retrying" {
		if time.Now().After(deadline) {
			t.Fatal("canceled retry retained the attachment slot")
		}
	}
	c.Assert(attachmentStatus(t, client, false), qt.DeepEquals, first)
	c.Assert(attachmentStatus(t, client, true).State, qt.Equals, "attached")
	closeClient()
	c.Assert(r.released.Load(), qt.Equals, int32(1))
}

func TestResilientNotificationOutlivesRetry(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	server, peer := net.Pipe()
	t.Cleanup(func() { c.Check(peer.Close(), qt.IsNil) })
	t.Cleanup(func() { c.Check(server.Close(), qt.IsNil) })
	wire := NewTransport(server, nil)
	r := &testRouter{}
	conn := &connection{router: r, lifetime: t.Context(), wire: wire, selection: Selection{Root: "/a", Multi: true, Resilient: true},
		workspace: workspaceAttachment{State: "degraded"}}
	t.Cleanup(func() { c.Check(conn.release(), qt.IsNil) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	// Hold the writer until the binding is published. The request can be
	// canceled now, but the client still needs the new catalog.
	wire.writeMu.Lock()
	go func() {
		_, err := conn.workspaceStatus(ctx, json.RawMessage(`{"retry":true}`))
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn.mu.Lock()
		published := conn.binding != nil
		conn.mu.Unlock()
		if published {
			break
		}
		if time.Now().After(deadline) {
			wire.writeMu.Unlock()
			t.Fatal("retry never published the binding")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	wire.writeMu.Unlock()
	c.Assert(peer.SetReadDeadline(time.Now().Add(3*time.Second)), qt.IsNil)
	var message struct{ Method string }
	c.Assert(json.NewDecoder(peer).Decode(&message), qt.IsNil)
	c.Assert(message.Method, qt.Equals, "notifications/tools/list_changed")
	c.Assert(<-done, qt.IsNil)
}

func TestResilientInactiveHasNoImplicitRetryTarget(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r := &testRouter{}
	client, _ := connectTest(t, r, Selection{CWD: "/a", Multi: true, Resilient: true}, nil)
	c.Assert(attachmentStatus(t, client, true).State, qt.Equals, "inactive")
	c.Assert(r.initializing.Load(), qt.Equals, int32(0))
	r.mu.Lock()
	defer r.mu.Unlock()
	c.Assert(r.selections, qt.HasLen, 0)
}
