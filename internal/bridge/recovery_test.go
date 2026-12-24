package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"regexp"
	"slices"
	"strings"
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

// callFailure returns the error that a tool result carries, and its text.
func callFailure(t *testing.T, client *mcp.ClientSession, tool string) (contract.Failure, string) {
	t.Helper()
	c := qt.New(t)
	resp, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool})
	c.Assert(err, qt.IsNil)
	text, ok := resp.Content[0].(*mcp.TextContent)
	c.Assert(ok, qt.IsTrue)
	if !resp.IsError {
		return contract.Failure{}, text.Text
	}
	data, err := json.Marshal(resp.Meta[contract.ErrorMetadataKey])
	c.Assert(err, qt.IsNil)
	var failure contract.Failure
	c.Assert(json.Unmarshal(data, &failure), qt.IsNil)
	c.Assert(text.Text, qt.Not(qt.Contains), "secret")
	return failure, text.Text
}

func toolNames(t *testing.T, client *mcp.ClientSession) []string {
	t.Helper()
	c := qt.New(t)
	listed, err := client.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func resilientClient(t *testing.T, router *testRouter, lookup <-chan Lookup, selection Selection, changed chan<- struct{}) (*mcp.ClientSession, func()) {
	t.Helper()
	selection.Multi, selection.Resilient = true, true
	options := &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}}
	if changed != nil {
		options.ToolListChangedHandler = func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} }
	}
	return connectClientTestWithLookup(t, router, selection, lookup, mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, options), nil, 30*time.Second, 2*time.Minute)
}

func refusal(code contract.Code) error {
	return contract.NewError(code, contract.Identity{}, errors.New("secret backend diagnostic"))
}

// The client gets its answer and the complete catalog while nothing is
// loaded, and one call covers a load of ordinary length.
func TestResilientConnectionDoesNotWaitForTheProject(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(15 * time.Second)
			return nil
		}}
		changed := make(chan struct{}, 2)
		start := time.Now()
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, changed)
		names := toolNames(t, client)
		status := attachmentStatus(t, client, false)
		c.Assert(time.Since(start), qt.Equals, time.Duration(0))
		c.Assert(client.InitializeResult().Instructions, qt.Equals, resilientInstructions)
		c.Assert(names, qt.Contains, "go_search")
		c.Assert(names, qt.Not(qt.Contains), "go_vulncheck")
		c.Assert(names, qt.Contains, "goplsd_dispatch")
		c.Assert(names, qt.Contains, workspaceStatusToolName)
		for _, name := range regexp.MustCompile(`\bgo(plsd)?_[a-z_]+`).FindAllString(resilientInstructions, -1) {
			c.Check(names, qt.Contains, name)
		}
		c.Assert(status.State, qt.Equals, stateLoading)
		c.Assert(status.Stage, qt.Equals, stageAnalyzing)

		_, text := callFailure(t, client, "go_native")
		c.Assert(time.Since(start), qt.Equals, 15*time.Second)
		c.Assert(text, qt.Not(qt.Equals), "")
		status = attachmentStatus(t, client, false)
		c.Assert(status.State, qt.Equals, stateAttached)
		c.Assert(status.ContextID, qt.Equals, "context-a")
		// The test engine offers other tools than the pinned one.
		<-changed
		c.Assert(toolNames(t, client), qt.Contains, "go_native")
		c.Assert(toolNames(t, client), qt.Not(qt.Contains), "go_search")
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(1))
	})
}

func TestResilientCallExplainsALongLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(70 * time.Second)
			return nil
		}}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		start := time.Now()
		for i := range 3 {
			failure, text := callFailure(t, client, "go_native")
			c.Assert(time.Since(start), qt.Equals, time.Duration(i+1)*loadWait)
			c.Assert(failure.Code, qt.Equals, contract.CodeNotReady)
			c.Assert(failure.Retryable, qt.IsTrue)
			c.Assert(failure.RetryAfterMillis, qt.Equals, retryAfter.Milliseconds())
			c.Assert(text, qt.Contains, "still loading")
			c.Assert(text, qt.Contains, "Repeat the same call")
		}
		// Other projects do not wait for this one.
		before := time.Now()
		resp, err := client.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "goplsd_dispatch", Arguments: map[string]any{"contextId": "context-b", "tool": "go_native", "arguments": map[string]any{}},
		})
		c.Assert(err, qt.IsNil)
		c.Assert(resp.IsError, qt.IsFalse)
		c.Assert(time.Since(before), qt.Equals, time.Duration(0))
		failure, _ := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.Code(""))
		c.Assert(time.Since(start), qt.Equals, 70*time.Second)
		closeClient()
	})
}

// The service gives a load two minutes. The next attempt continues from its
// caches, so running out of time is not the end.
func TestResilientLoadContinuesAfterATimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var attempts atomic.Int32
		router := &testRouter{onInitialize: func(ctx context.Context) error {
			if attempts.Add(1) < 3 {
				<-ctx.Done()
				return refusal(contract.CodeTimeout)
			}
			return nil
		}}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		time.Sleep(125 * time.Second)
		status := attachmentStatus(t, client, false)
		c.Assert(status.State, qt.Equals, stateLoading)
		c.Assert(status.Attempt, qt.Equals, 2)
		c.Assert(status.Failure.Code, qt.Equals, contract.CodeTimeout)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		c.Assert(attachmentStatus(t, client, false).State, qt.Equals, stateAttached)
		closeClient()
	})
}

func TestResilientLoadGivesUpEventually(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var attempts atomic.Int32
		router := &testRouter{onInitialize: func(context.Context) error {
			attempts.Add(1)
			return refusal(contract.CodeOverloaded)
		}}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		time.Sleep(time.Minute)
		synctest.Wait()
		status := attachmentStatus(t, client, false)
		c.Assert(status.State, qt.Equals, stateDegraded)
		c.Assert(status.Failure.Code, qt.Equals, contract.CodeOverloaded)
		c.Assert(attempts.Load(), qt.Equals, int32(maxLoadAttempts))
		closeClient()
	})
}

// A repaired project works with the next call. The client keeps the same
// connection and the same catalog.
func TestResilientCallRepeatsAFailedLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var attempts atomic.Int32
		var repaired atomic.Bool
		router := &testRouter{onInitialize: func(context.Context) error {
			attempts.Add(1)
			if !repaired.Load() {
				return refusal(contract.CodeWorkspaceChecksumMissing)
			}
			return nil
		}}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a", Profile: "profile-a"}, nil)
		failure, text := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.CodeWorkspaceChecksumMissing)
		c.Assert(text, qt.Contains, "go.work.sum")
		c.Assert(toolNames(t, client), qt.Contains, "go_search")
		status := attachmentStatus(t, client, false)
		c.Assert(status.State, qt.Equals, stateDegraded)
		c.Assert(status.NextStep, qt.Contains, "go.work.sum")
		// A second call right away gets the same answer without a new load.
		_, again := callFailure(t, client, "go_native")
		c.Assert(again, qt.Equals, text)
		c.Assert(attempts.Load(), qt.Equals, int32(1))

		repaired.Store(true)
		time.Sleep(retryInterval)
		failure, _ = callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.Code(""))
		c.Assert(attempts.Load(), qt.Equals, int32(2))
		router.mu.Lock()
		for _, selection := range router.selections {
			c.Check(selection.Root, qt.Equals, "/a")
			c.Check(selection.Profile, qt.Equals, "profile-a")
		}
		router.mu.Unlock()
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(1))
	})
}

func TestResilientExplicitRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var attempts atomic.Int32
		router := &testRouter{onInitialize: func(context.Context) error {
			if attempts.Add(1) == 1 {
				return refusal(contract.CodeModuleInputsUnavailable)
			}
			time.Sleep(time.Second)
			return nil
		}}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		synctest.Wait()
		for _, args := range []map[string]any{{"retry": "true"}, {"root": "/b", "retry": true}, {"contextId": "context-b"}} {
			invalid, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: workspaceStatusToolName, Arguments: args})
			c.Assert(err, qt.IsNil)
			c.Assert(invalid.IsError, qt.IsTrue)
		}
		c.Assert(attempts.Load(), qt.Equals, int32(1))
		recovered := attachmentStatus(t, client, true)
		c.Assert(recovered.State, qt.Equals, stateAttached)
		c.Assert(recovered.Failure, qt.IsNil)
		c.Assert(attachmentStatus(t, client, true), qt.DeepEquals, recovered)
		c.Assert(attempts.Load(), qt.Equals, int32(2))
		closeClient()
	})
}

// The service retires a workspace when its configuration changes. Asking the
// user to reconnect for that would lose the session's tools.
func TestResilientCallFollowsARetiredWorkspace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		var calls atomic.Int32
		router := &testRouter{}
		router.onCall = func(_ context.Context, b *testBinding, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			if calls.Add(1) == 1 {
				return nil, contract.NewError(contract.CodeStaleGeneration, b.metadata().Identity, nil)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "answer"}}}, nil
		}
		client, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		failure, text := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.Code(""))
		c.Assert(text, qt.Equals, "answer")
		c.Assert(router.initializing.Load(), qt.Equals, int32(2))
		c.Assert(router.released.Load(), qt.Equals, int32(1))
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(2))
	})
}

func TestResilientLauncherAnswersLater(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{}
		lookup := make(chan Lookup, 2)
		changed := make(chan struct{}, 2)
		client, closeClient := resilientClient(t, router, lookup, Selection{CWD: "/a"}, changed)
		c.Assert(attachmentStatus(t, client, false).Stage, qt.Equals, stageLocating)
		start := time.Now()
		c.Assert(toolNames(t, client), qt.Contains, "go_search")
		c.Assert(time.Since(start), qt.Equals, locateWait)
		c.Assert(toolsLoadedAtOnce(t, client), qt.HasLen, 0)

		lookup <- Lookup{Root: "/a", Preparing: true}
		synctest.Wait()
		c.Assert(attachmentStatus(t, client, false).Stage, qt.Equals, stagePreparing)
		c.Assert(router.initializing.Load(), qt.Equals, int32(0))
		c.Assert(changed, qt.HasLen, 1)
		c.Assert(toolsLoadedAtOnce(t, client), qt.HasLen, 1)
		_, text := callFailure(t, client, "go_native")
		c.Assert(text, qt.Contains, stagePreparing)

		lookup <- Lookup{Root: "/a"}
		synctest.Wait()
		c.Assert(attachmentStatus(t, client, false).State, qt.Equals, stateAttached)
		closeClient()
	})
}

func toolsLoadedAtOnce(t *testing.T, client *mcp.ClientSession) []string {
	t.Helper()
	listed, err := client.ListTools(t.Context(), nil)
	qt.New(t).Assert(err, qt.IsNil)
	var names []string
	for _, tool := range listed.Tools {
		if tool.Meta["anthropic/alwaysLoad"] == true {
			names = append(names, tool.Name)
		}
	}
	slices.Sort(names)
	return names
}

// An agent does not search for a definition while it has grep. In a directory
// without a Go project, the definitions would only take room.
func TestFrequentToolsAreLoadedAtOnce(t *testing.T) {
	t.Parallel()
	want := []string{"go_query"}
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		changed := make(chan struct{}, 1)
		client, closeClient := resilientClient(t, &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(time.Minute)
			return refusal(contract.CodeInvalidConfiguration)
		}}, nil, Selection{Root: "/a"}, changed)
		c.Assert(toolsLoadedAtOnce(t, client), qt.DeepEquals, want)
		time.Sleep(2 * time.Minute)
		c.Assert(attachmentStatus(t, client, false).State, qt.Equals, stateDegraded)
		c.Assert(toolsLoadedAtOnce(t, client), qt.DeepEquals, want)
		c.Assert(changed, qt.HasLen, 0)
		closeClient()

		client, closeClient = resilientClient(t, &testRouter{}, nil, Selection{}, nil)
		c.Assert(toolNames(t, client), qt.Contains, "go_search")
		c.Assert(toolsLoadedAtOnce(t, client), qt.HasLen, 0)
		closeClient()
	})

	// The launcher finds the project after the client has read the list.
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		lookup, changed := make(chan Lookup, 1), make(chan struct{}, 1)
		client, closeClient := resilientClient(t, &testRouter{onInitialize: func(context.Context) error {
			return refusal(contract.CodeInvalidConfiguration)
		}}, lookup, Selection{CWD: "/a"}, changed)
		c.Assert(toolsLoadedAtOnce(t, client), qt.HasLen, 0)
		lookup <- Lookup{Root: "/a"}
		<-changed
		c.Assert(toolsLoadedAtOnce(t, client), qt.DeepEquals, want)
		closeClient()
	})
	for _, tool := range nativeTools() {
		qt.New(t).Check(tool.Meta["anthropic/alwaysLoad"], qt.IsNil) // The catalog is shared.
	}
}

func TestResilientLauncherFindsNoProject(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name, state, message string
		answer               Lookup
	}{
		{name: "none", state: stateInactive, message: "goplsd_contexts"},
		{name: "failed", state: stateDegraded, message: "client's log", answer: Lookup{Failed: true}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := &testRouter{}
				lookup := make(chan Lookup, 2)
				lookup <- row.answer
				client, closeClient := resilientClient(t, router, lookup, Selection{CWD: "/a"}, nil)
				names := toolNames(t, client)
				c.Assert(names, qt.Contains, "goplsd_contexts")
				synctest.Wait()
				// A call can still name another project by a path.
				names = toolNames(t, client)
				c.Assert(names, qt.Contains, "go_search")
				c.Assert(names, qt.Contains, "go_file_context")
				c.Assert(slices.Contains(names, "go_workspace"), qt.Equals, row.state != stateInactive)
				c.Assert(attachmentStatus(t, client, true).State, qt.Equals, row.state)
				failure, text := callFailure(t, client, "go_search")
				c.Assert(failure.Code, qt.Equals, contract.CodeUnavailableRoot)
				c.Assert(text, qt.Contains, row.message)
				c.Assert(router.initializing.Load(), qt.Equals, int32(0))
				closeClient()
			})
		})
	}
}

// A client that leaves cancels the load. A result that arrives too late is
// released.
func TestResilientCloseJoinsTheLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &testRouter{onInitialize: func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(500 * time.Millisecond) // a process that exits slowly
			return nil
		}}
		_, closeClient := resilientClient(t, router, nil, Selection{Root: "/a"}, nil)
		synctest.Wait()
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(1))
	})
}

func TestResilientSelectionIsChecked(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name      string
		selection Selection
		lookup    bool
	}{
		{name: "single", selection: Selection{Root: "/a", Resilient: true}},
		{name: "editor", selection: Selection{EditorSession: "e", Multi: true, Resilient: true}},
		{name: "lookup of a strict connection", selection: Selection{Multi: true}, lookup: true},
		{name: "lookup and a root", selection: Selection{Root: "/a", Multi: true, Resilient: true}, lookup: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			left, right := net.Pipe()
			t.Cleanup(func() { c.Check(right.Close(), qt.IsNil) })
			var lookup chan Lookup
			if row.lookup {
				lookup = make(chan Lookup)
			}
			done := make(chan error, 1)
			go func() {
				done <- RunWithLookup(t.Context(), NewTransport(left, nil), &testRouter{}, row.selection, lookup, nil, time.Second, time.Second)
			}()
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			_, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: right, Writer: right, MaxLineLength: MaxFrame}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
			c.Assert(err, qt.ErrorMatches, ".*configuration is invalid.*")
			c.Assert(<-done, qt.IsNil)
		})
	}
}

// Many clients show an agent only this text and the names of the tools.
func TestResilientInstructionsNameTheTools(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	if size := len(resilientInstructions); size >= 2048 {
		c.Errorf("%d bytes, and Claude Code cuts the text after 2 KB", size)
	}
	first, _, _ := strings.Cut(resilientInstructions, "\n")
	c.Assert(len(first) <= 250, qt.IsTrue, qt.Commentf("Codex cuts the first line, it has %d bytes", len(first)))
	c.Assert(first, qt.Contains, "instead of grep")
	for _, tool := range append([]string{"go_diagnostics"}, frequentTools...) {
		c.Check(first, qt.Contains, tool)
	}
	for _, tool := range []string{"go_query", "go_call_hierarchy", "go_diagnostics"} {
		c.Check(resilientInstructions, qt.Contains, "\n- "+tool+": ")
	}
	for _, tool := range []string{"go_search", "go_symbol_source", "go_symbol_references", "go_package_api"} {
		c.Check(resilientInstructions, qt.Contains, tool)
	}
	c.Assert(len(queryDefinition().Description) < 2048, qt.IsTrue)
}
