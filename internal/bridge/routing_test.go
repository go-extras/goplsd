package bridge

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

func rootsClient(uris ...string) *mcp.Client {
	options := &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{RootsV2: &mcp.RootCapabilities{ListChanged: true}}} //nolint:staticcheck // These tests exercise the qualified MCP 2025-11-25 roots contract.
	client := mcp.NewClient(&mcp.Implementation{Name: "roots-test", Version: "1"}, options)
	addRoots(client, uris...)
	return client
}

//nolint:staticcheck // Exercise the real SDK roots APIs required by the qualified MCP 2025-11-25 protocol.
func addRoots(client *mcp.Client, uris ...string) {
	roots := make([]*mcp.Root, 0, len(uris))
	for _, uri := range uris {
		roots = append(roots, &mcp.Root{URI: uri})
	}
	client.AddRoots(roots...)
}

func routingValue[T any](t *testing.T, values <-chan T) T {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("routing operation did not complete")
		var zero T
		return zero
	}
}

func routingState(router *testRouter) ([]Selection, []string) {
	router.mu.Lock()
	defer router.mu.Unlock()
	return slices.Clone(router.selections), slices.Clone(router.clients)
}

func TestBridgeNegotiatedRootsListAfterInitialized(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{}
	client := rootsClient("file:///negotiated")
	var initialized atomic.Bool
	client.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "notifications/initialized" {
				initialized.Store(true)
			}
			return next(ctx, method, request)
		}
	})
	requested, allow := make(chan bool, 1), make(chan struct{})
	var once sync.Once
	allowRoots := func() { once.Do(func() { close(allow) }) }
	defer allowRoots()
	client.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "roots/list" {
				requested <- initialized.Load()
				select {
				case <-allow:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return next(ctx, method, request)
		}
	})
	session, _ := connectClientTest(t, router, Selection{CWD: "/launcher"}, client)
	c.Assert(routingValue(t, requested), qt.IsTrue)
	type listed struct {
		result *mcp.ListToolsResult
		err    error
	}
	completed := make(chan listed, 1)
	go func() {
		result, err := session.ListTools(t.Context(), nil)
		completed <- listed{result, err}
	}()
	selections, _ := routingState(router)
	c.Assert(selections, qt.HasLen, 0)
	allowRoots()
	outcome := routingValue(t, completed)
	c.Assert(outcome.err, qt.IsNil)
	c.Assert(outcome.result.Tools, qt.HasLen, 1)
	selections, _ = routingState(router)
	c.Assert(selections, qt.DeepEquals, []Selection{{CWD: "/launcher", Roots: []string{"file:///negotiated"}}})
}

func TestBridgeExplicitSelectionIgnoresRootsChanges(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		selection Selection
	}{
		{"explicit root", Selection{Root: "/selected", CWD: "/launcher"}},
		{"explicit context", Selection{ContextID: "context-b", CWD: "/launcher"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			router := &testRouter{}
			client := rootsClient("file:///client-root")
			var rootRequests atomic.Int32
			client.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
					if method == "roots/list" {
						rootRequests.Add(1)
					}
					return next(ctx, method, request)
				}
			})
			session, closeSession := connectClientTest(t, router, test.selection, client)
			addRoots(client, "file:///new-client-root")
			// SDK notifications are handled synchronously before a later ping.
			c.Assert(session.Ping(t.Context(), nil), qt.IsNil)
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
			c.Assert(err, qt.IsNil)
			c.Assert(result.IsError, qt.IsFalse)
			selections, _ := routingState(router)
			c.Assert(selections, qt.DeepEquals, []Selection{test.selection})
			c.Assert(rootRequests.Load(), qt.Equals, int32(0))
			c.Assert(router.released.Load(), qt.Equals, int32(0))
			closeSession()
			c.Assert(router.released.Load(), qt.Equals, int32(1))
		})
	}
}

type routedCall struct {
	contextID string
	result    *mcp.CallToolResult
	err       error
}

func assertRoutingFailure(t *testing.T, call routedCall, want contract.Code) {
	t.Helper()
	c := qt.New(t)
	c.Assert(call.err, qt.IsNil)
	c.Assert(call.result, qt.IsNotNil)
	c.Assert(call.result.IsError, qt.IsTrue)
	data, err := json.Marshal(call.result.Meta[contract.ErrorMetadataKey])
	c.Assert(err, qt.IsNil)
	var failure contract.Failure
	c.Assert(json.Unmarshal(data, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, want)
}

func TestBridgeImplicitRootsChangeRetiresActiveAndRejectsLaterCalls(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &testRouter{started: make(chan string, 1), releases: make(chan string, 1)}
	client := rootsClient("file:///original")
	session, closeSession := connectClientTest(t, router, Selection{CWD: "/launcher"}, client)
	_, err := session.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	completed := make(chan routedCall, 1)
	go func() {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_wait"})
		completed <- routedCall{result: result, err: err}
	}()
	c.Assert(routingValue(t, router.started), qt.Not(qt.Equals), "")
	addRoots(client, "file:///changed")
	c.Assert(session.Ping(t.Context(), nil), qt.IsNil)
	c.Assert(routingValue(t, router.releases), qt.Equals, "context-a")
	assertRoutingFailure(t, routingValue(t, completed), contract.CodeStaleGeneration)
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
	assertRoutingFailure(t, routedCall{result: result, err: err}, contract.CodeStaleGeneration)
	selections, _ := routingState(router)
	c.Assert(selections, qt.DeepEquals, []Selection{{CWD: "/launcher", Roots: []string{"file:///original"}}})
	c.Assert(router.calls.Load(), qt.Equals, int32(1))
	c.Assert(router.released.Load(), qt.Equals, int32(1))
	closeSession()
	c.Assert(router.released.Load(), qt.Equals, int32(1))
}

func TestContextsByPath(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	session, closeClient := connectClientTest(t, &testRouter{}, Selection{Root: "/a", Multi: true}, mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil))
	defer closeClient()
	for _, test := range []struct {
		arguments map[string]any
		want      []string
	}{
		{nil, []string{"/a", "/b"}},
		{map[string]any{"path": "/b/file.go"}, []string{"/b/file.go"}},
	} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_contexts", Arguments: test.arguments})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse)
		text, ok := result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		var choices []Choice
		c.Assert(json.Unmarshal([]byte(text.Text), &choices), qt.IsNil)
		roots := make([]string, len(choices))
		for i, choice := range choices {
			roots[i] = choice.Root
		}
		c.Assert(roots, qt.DeepEquals, test.want)
	}
}

func TestBridgeConcurrentMultiContextDispatchKeepsCapturedIdentities(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	type dispatch struct {
		contextID string
		clientID  string
		tool      string
		arguments json.RawMessage
	}
	started := make(chan dispatch, 2)
	allow := map[string]chan struct{}{"context-a": make(chan struct{}), "context-b": make(chan struct{})}
	resume := map[string]func(){}
	for contextID, gate := range allow {
		var once sync.Once
		resume[contextID] = func() { once.Do(func() { close(gate) }) }
	}
	defer func() {
		for _, unblock := range resume {
			unblock()
		}
	}()
	router := &testRouter{releases: make(chan string, 2)}
	router.onCall = func(ctx context.Context, binding *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		arguments, err := json.Marshal(params.Arguments)
		if err != nil {
			return nil, err
		}
		started <- dispatch{binding.contextID, binding.id, params.Name, arguments}
		select {
		case <-allow[binding.contextID]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(arguments)}}, Meta: mcp.Meta{"native": "retained"}}, nil
	}
	session, closeSession := connectTest(t, router, Selection{CWD: "/launcher", Multi: true}, nil)
	completed := make(chan routedCall, 2)
	for _, contextID := range []string{"context-a", "context-b"} {
		go func() {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_dispatch", Arguments: map[string]any{"contextId": contextID, "tool": "go_native", "arguments": map[string]string{"query": contextID}}})
			completed <- routedCall{contextID, result, err}
		}()
	}
	captured := make(map[string]dispatch)
	for range 2 {
		call := routingValue(t, started)
		captured[call.contextID] = call
		c.Assert(call.tool, qt.Equals, "go_native")
		var arguments map[string]string
		c.Assert(json.Unmarshal(call.arguments, &arguments), qt.IsNil)
		c.Assert(arguments, qt.DeepEquals, map[string]string{"query": call.contextID})
	}
	c.Assert(captured, qt.HasLen, 2)
	c.Assert(captured["context-a"].clientID, qt.Not(qt.Equals), "")
	c.Assert(captured["context-a"].clientID, qt.Equals, captured["context-b"].clientID)
	for index, contextID := range []string{"context-b", "context-a"} {
		resume[contextID]()
		call := routingValue(t, completed)
		c.Assert(call.contextID, qt.Equals, contextID)
		c.Assert(call.err, qt.IsNil)
		c.Assert(call.result.IsError, qt.IsFalse)
		c.Assert(call.result.Meta["native"], qt.Equals, "retained")
		data, err := json.Marshal(call.result.Meta[MetadataKey])
		c.Assert(err, qt.IsNil)
		var metadata manager.Metadata
		c.Assert(json.Unmarshal(data, &metadata), qt.IsNil)
		c.Assert(metadata.Identity.ContextID, qt.Equals, contextID)
		c.Assert(metadata.OriginClient, qt.Equals, captured[contextID].clientID)
		text, ok := call.result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		c.Assert(text.Text, qt.Equals, string(captured[contextID].arguments))
		c.Assert(routingValue(t, router.releases), qt.Equals, contextID)
		c.Assert(router.released.Load(), qt.Equals, int32(index+1))
	}
	selections, clients := routingState(router)
	slices.SortFunc(selections, func(a, b Selection) int { return strings.Compare(a.ContextID, b.ContextID) })
	c.Assert(selections, qt.DeepEquals, []Selection{{ContextID: "context-a"}, {ContextID: "context-b"}})
	c.Assert(clients, qt.DeepEquals, []string{captured["context-a"].clientID, captured["context-a"].clientID})
	closeSession()
	c.Assert(router.released.Load(), qt.Equals, int32(2))
}
