package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestMCPClientClosePreservesGracefulResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		server := mcp.NewServer(&mcp.Implementation{Name: "graceful", Version: "test"}, nil)
		started, release := make(chan struct{}), make(chan struct{})
		releaseHandler := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseHandler)
		mcp.AddTool(server, &mcp.Tool{Name: "finish", Description: "finishes during graceful close"},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				close(started)
				<-release
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "finished"}}}, nil, nil
			})
		client, err := newMCPClient(t.Context(), server, contract.Identity{ContextID: "engine"})
		c.Assert(err, qt.IsNil)
		called := make(chan struct{})
		var result *mcp.CallToolResult
		var callErr error
		go func() {
			result, callErr = client.CallTool(context.Background(), &mcp.CallToolParams{Name: "finish"})
			close(called)
		}()
		<-started
		closed := make(chan error, 1)
		go func() { closed <- client.Close() }()
		synctest.Wait()
		releaseHandler()
		<-called
		c.Assert(callErr, qt.IsNil)
		c.Assert(result.Content, qt.HasLen, 1)
		content, ok := result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		c.Assert(content.Text, qt.Equals, "finished")
		c.Assert(<-closed, qt.IsNil)
	})
}

// Close ends a request that does not finish on its own within the close
// timeout, and reports the timeout.
func TestMCPClientCloseIsBounded(t *testing.T) {
	c := qt.New(t)
	previous := mcpCloseTimeout
	mcpCloseTimeout = 100 * time.Millisecond
	t.Cleanup(func() { mcpCloseTimeout = previous })

	server := mcp.NewServer(&mcp.Implementation{Name: "blocking", Version: "test"}, nil)
	started := make(chan struct{})
	mcp.AddTool(server, &mcp.Tool{Name: "block", Description: "waits until its request ends"},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			close(started)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		})
	identity := contract.Identity{ContextID: "engine", Generation: 1, BackendEpoch: 1}
	client, err := newMCPClient(t.Context(), server, identity)
	c.Assert(err, qt.IsNil)

	called := make(chan error, 1)
	go func() {
		_, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "block"})
		called <- err
	}()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	select {
	case err := <-closed:
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(failure.Data().Code, qt.Equals, contract.CodeTimeout)
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited for the active request")
	}
	select {
	case err := <-called:
		c.Assert(err, qt.IsNotNil)
	case <-time.After(10 * time.Second):
		t.Fatal("the active request did not end")
	}
	c.Assert(client.Close(), qt.ErrorMatches, `.*`+string(contract.CodeTimeout)+`.*`)
}

// Even a handler that ignores cancellation must not keep Close waiting. Its
// transport is interrupted, and the SDK cleanup finishes when the handler exits.
func TestMCPClientCloseBoundsUncooperativeHandler(t *testing.T) {
	c := qt.New(t)
	previous := mcpCloseTimeout
	mcpCloseTimeout = 100 * time.Millisecond
	t.Cleanup(func() { mcpCloseTimeout = previous })

	server := mcp.NewServer(&mcp.Implementation{Name: "uncooperative", Version: "test"}, nil)
	started, finished, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseHandler := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHandler)
	mcp.AddTool(server, &mcp.Tool{Name: "block", Description: "ignores request cancellation"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			close(started)
			defer close(finished)
			<-release
			return &mcp.CallToolResult{}, nil, nil
		})
	identity := contract.Identity{ContextID: "engine", Generation: 1, BackendEpoch: 1}
	client, err := newMCPClient(t.Context(), server, identity)
	c.Assert(err, qt.IsNil)
	called := make(chan error, 1)
	go func() {
		_, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "block"})
		called <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- client.Close() }()
	select {
	case err := <-closed:
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(failure.Data().Code, qt.Equals, contract.CodeTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the uncooperative handler")
	}
	select {
	case <-finished:
		t.Fatal("the handler finished before the test released it")
	default:
	}
	select {
	case err := <-called:
		c.Assert(err, qt.IsNotNil)
	case <-time.After(5 * time.Second):
		t.Fatal("the active request did not end")
	}
	c.Assert(client.Close(), qt.ErrorMatches, `.*`+string(contract.CodeTimeout)+`.*`)
	releaseHandler()
	joined := make(chan error, 1)
	go func() {
		joined <- errors.Join(client.client.Wait(), client.server.Wait())
	}()
	select {
	case err := <-joined:
		if err != nil {
			t.Logf("SDK sessions ended after transport interruption: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the SDK sessions did not finish after releasing the handler")
	}
}
