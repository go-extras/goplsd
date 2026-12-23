package bridge

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// sourceRouter has a partial answer for go_native, a tool of the test engine.
type sourceRouter struct {
	*testRouter
	asked  atomic.Int32
	refuse bool
}

func (*sourceRouter) SourceTools() []string { return []string{"go_native"} }

func (r *sourceRouter) SourceAnswer(_ context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error) {
	r.asked.Add(1)
	if r.refuse {
		return SourceAnswer{}, refusal(contract.CodeNotReady)
	}
	return SourceAnswer{Text: selection.Root + " " + tool + " " + string(arguments), CanMiss: "some things"}, nil
}

func partialClient(t *testing.T, router *sourceRouter) (*mcp.ClientSession, func()) {
	t.Helper()
	return connectClientTestWithLookup(t, router, Selection{Root: "/a", Multi: true, Resilient: true}, nil,
		mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
}

func partialDetails(t *testing.T, result *mcp.CallToolResult) (details partial, texts []string) {
	t.Helper()
	c := qt.New(t)
	c.Assert(result.IsError, qt.IsFalse)
	for _, content := range result.Content {
		text, ok := content.(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		texts = append(texts, text.Text)
	}
	if result.Meta[PartialMetadataKey] != nil {
		data, err := json.Marshal(result.Meta[PartialMetadataKey])
		c.Assert(err, qt.IsNil)
		c.Assert(json.Unmarshal(data, &details), qt.IsNil)
		c.Assert(result.Meta[MetadataKey], qt.IsNil)
	}
	return details, texts
}

// The same call has a partial answer during the load and the complete one
// after it. The client does nothing special.
func TestPartialAnswerDuringALongLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{testRouter: &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(40 * time.Second)
			return nil
		}}}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		call := func() (partial, []string) {
			t.Helper()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Arguments: map[string]any{"query": "x"}})
			c.Assert(err, qt.IsNil)
			return partialDetails(t, result)
		}
		for range 2 {
			// Only the first call waits, and not for the whole load.
			details, texts := call()
			c.Assert(time.Since(start), qt.Equals, partialWait)
			c.Assert(details, qt.DeepEquals, partial{Basis: "source files", CanMiss: "some things", State: stateLoading, Stage: stageAnalyzing, RetryAfterMillis: retryAfter.Milliseconds()})
			c.Assert(texts, qt.HasLen, 2)
			c.Assert(texts[0], qt.Matches, `PARTIAL ANSWER .* It can miss some things\. The Go project is still loading \(.*, 5 seconds so far\)\. Repeat the same call later .*`)
			c.Assert(texts[1], qt.Equals, `/a go_native {"query":"x"}`)
		}
		// A tool without a partial answer waits, and then names the others.
		failure, text := callFailure(t, client, "go_rename_symbol")
		c.Assert(failure.Code, qt.Equals, contract.CodeNotReady)
		c.Assert(time.Since(start), qt.Equals, partialWait+loadWait)
		c.Assert(text, qt.Contains, "these tools give a partial answer from the source files: go_native.")

		time.Sleep(20 * time.Second)
		synctest.Wait()
		details, texts := call()
		c.Assert(details, qt.DeepEquals, partial{})
		c.Assert(texts[0], qt.Not(qt.Contains), "PARTIAL")
		c.Assert(router.asked.Load(), qt.Equals, int32(2))
		closeClient()
	})
}

func TestShortLoadHasNoPartialAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{testRouter: &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(partialWait - time.Second)
			return nil
		}}}
		client, closeClient := partialClient(t, router)
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
		c.Assert(err, qt.IsNil)
		details, _ := partialDetails(t, result)
		c.Assert(details, qt.DeepEquals, partial{})
		c.Assert(router.asked.Load(), qt.Equals, int32(0))
		closeClient()
	})
}

// If the source files have no answer, the call waits like any other.
func TestCallWaitsWithoutAPartialAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{refuse: true, testRouter: &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(15 * time.Second)
			return nil
		}}}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		failure, _ := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.Code(""))
		c.Assert(time.Since(start), qt.Equals, 15*time.Second)
		c.Assert(router.asked.Load(), qt.Equals, int32(1))
		closeClient()
	})
}

// A project that cannot be loaded can still be read. The answer gives the
// reason, so that the agent can repair it.
func TestPartialAnswerOfABrokenProject(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{testRouter: &testRouter{onInitialize: func(context.Context) error { return refusal(contract.CodeWorkspaceLoadFailed) }}}
		client, closeClient := partialClient(t, router)
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
		c.Assert(err, qt.IsNil)
		details, texts := partialDetails(t, result)
		c.Assert(details.State, qt.Equals, stateDegraded)
		c.Assert(details.Failure.Code, qt.Equals, contract.CodeWorkspaceLoadFailed)
		c.Assert(details.RetryAfterMillis, qt.Equals, int64(0))
		c.Assert(texts[0], qt.Contains, "The Go project could not be loaded: ")
		c.Assert(texts[0], qt.Not(qt.Contains), "secret")
		failure, _ := callFailure(t, client, "go_rename_symbol")
		c.Assert(failure.Code, qt.Equals, contract.CodeWorkspaceLoadFailed)
		closeClient()
	})
}
