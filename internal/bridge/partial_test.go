package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/sourceview"
)

// sourceRouter has a partial answer for go_native, a tool of the test engine.
type sourceRouter struct {
	*testRouter
	asked  atomic.Int32
	refuse bool
	loaded bool // for other clients
}

func (r *sourceRouter) Loaded(_ context.Context, selection Selection) bool {
	return r.loaded && selection.Root != "/cold"
}

func (*sourceRouter) SourceTools() []string { return []string{"go_native"} }

func (r *sourceRouter) SourceAnswer(_ context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error) {
	r.asked.Add(1)
	if r.refuse {
		return SourceAnswer{}, refusal(contract.CodeNotReady)
	}
	return SourceAnswer{Text: selection.Root + " " + tool + " " + string(arguments), CanMiss: "some things"}, nil
}

// blockedRouter cannot read a cache until the user allows it.
type blockedRouter struct {
	*sourceRouter
	allowed atomic.Bool
}

func (r *blockedRouter) Access(context.Context, Selection) error {
	if r.allowed.Load() {
		return nil
	}
	return contract.NewAccessError(contract.AccessWaiting, "/Volumes/cache", true)
}

// Nothing fails while macOS waits for the user. The agent has to learn that
// repeating the call does not help.
func TestLoadThatWaitsForAccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &blockedRouter{sourceRouter: &sourceRouter{testRouter: &testRouter{}}}
		router.onInitialize = func(ctx context.Context) error {
			for !router.allowed.Load() {
				if !wait(ctx, time.Second) {
					return ctx.Err()
				}
			}
			return nil
		}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		const want = "goplsd cannot read /Volumes/cache until the user allows it in macOS. Ask the user to "
		failure, text := callFailure(t, client, "go_rename_symbol")
		c.Assert(time.Since(start), qt.Equals, partialWait)
		c.Assert(failure.Code, qt.Equals, contract.CodeNotReady)
		c.Assert(text, qt.Contains, want)
		c.Assert(text, qt.Not(qt.Contains), "temporary")

		router.refuse = true
		outline, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_symbol_source", Arguments: map[string]any{"file": "a.go"}})
		c.Assert(err, qt.IsNil)
		c.Assert(outline.IsError, qt.IsTrue)
		reason, err := json.Marshal(outline.Content)
		c.Assert(err, qt.IsNil)
		c.Assert(string(reason), qt.Contains, want)
		router.refuse = false

		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
		c.Assert(err, qt.IsNil)
		details, texts := partialDetails(t, result)
		c.Assert(texts[0], qt.Contains, "It can miss some things. "+want)
		c.Assert(details.Failure.Message, qt.Contains, want)
		time.Sleep(time.Second)
		c.Assert(attachmentStatus(t, client, false).NextStep, qt.Contains, want)

		// The reason stays the same after a load that ran out of time.
		time.Sleep(20 * time.Minute)
		status := attachmentStatus(t, client, false)
		c.Assert(status.State, qt.Equals, stateDegraded)
		c.Assert(status.NextStep, qt.Contains, want)
		_, text = callFailure(t, client, "go_rename_symbol")
		c.Assert(text, qt.Contains, want)

		router.allowed.Store(true)
		time.Sleep(retryInterval)
		failure, _ = callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.Code(""))
		closeClient()
	})
}

func partialClient(t *testing.T, router Router) (*mcp.ClientSession, func()) {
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

// A loaded project can need more than the time of a call, for example on a busy
// machine. The agent then still gets what the source files tell.
func TestPartialAnswerInPlaceOfALateOne(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{testRouter: &testRouter{onCall: func(ctx context.Context, _ *testBinding, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}}
		client, closeClient := partialClient(t, router)
		defer closeClient()
		start := time.Now()
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Arguments: map[string]any{"query": "x"}})
		c.Assert(err, qt.IsNil)
		c.Assert(time.Since(start), qt.Equals, 30*time.Second*3/4)
		details, texts := partialDetails(t, result)
		c.Assert(details, qt.DeepEquals, partial{Basis: "source files", CanMiss: "some things", State: stateAttached, RetryAfterMillis: retryAfter.Milliseconds()})
		c.Assert(texts, qt.DeepEquals, []string{
			"PARTIAL ANSWER from the source files, without type information. It can miss some things. The complete answer took too long. Repeat the same call later for it: goplsd keeps what it has loaded, so the next call is usually faster.",
			`/a go_native {"query":"x"}`,
		})

		// Without an answer from the source files, the failure stays.
		router.refuse = true
		failure, _ := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.CodeTimeout)
		// A tool without a partial answer has the whole time.
		start = time.Now()
		failure, _ = callFailure(t, client, "go_rename_symbol")
		c.Assert(failure.Code, qt.Equals, contract.CodeTimeout)
		c.Assert(time.Since(start), qt.Equals, 30*time.Second)
	})
}

// aheadRouter notes when a request reads the source files before it needs them.
type aheadRouter struct {
	queryRouter
	mu    sync.Mutex
	reads []time.Duration // since the start
	start time.Time
	read  func(context.Context)
}

func (r *aheadRouter) SourceAnswer(ctx context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error) {
	if tool != sourceview.ReadAhead {
		return r.queryRouter.SourceAnswer(ctx, selection, tool, arguments)
	}
	r.mu.Lock()
	r.reads = append(r.reads, time.Since(r.start))
	r.mu.Unlock()
	if r.read != nil {
		r.read(ctx)
	}
	return SourceAnswer{}, nil
}

// A late answer from the source files needs them quickly. But a question that
// has its answer in time must not read them.
func TestLateAnswersReadTheFilesAhead(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &aheadRouter{queryRouter: queryRouter{newCheckoutRouter(roots...)}}
		needs := time.Second
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			select {
			case <-time.After(needs):
				return next(ctx, b, params)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "G"}}}) // The project is loaded then.
		for _, test := range []struct {
			name      string
			needs     time.Duration
			tool      string
			arguments map[string]any
			want      []time.Duration
		}{
			{"in time", 10 * time.Second, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "G"}, {"search": "Op"}}}, nil},
			{"several late questions", time.Minute, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "G"}, {"symbol": "H"}, {"search": "Op"}}}, []time.Duration{28*time.Second*3/4 - maxSourceReserve}},
			{"a single tool", time.Minute, "go_search", map[string]any{"query": "Op"}, []time.Duration{30*time.Second*3/4 - maxSourceReserve}},
		} {
			router.mu.Lock()
			router.reads, router.start, needs = nil, time.Now(), test.needs
			router.mu.Unlock()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool, Arguments: test.arguments})
			c.Assert(err, qt.IsNil, qt.Commentf(test.name))
			c.Check(result.IsError, qt.IsFalse, qt.Commentf(test.name))
			c.Check(strings.Contains(answerText(c, result), "PARTIAL ANSWER"), qt.Equals, len(test.want) > 0, qt.Commentf(test.name))
			time.Sleep(time.Minute) // Nothing begins after the answer.
			router.mu.Lock()
			c.Assert(router.reads, qt.DeepEquals, test.want, qt.Commentf(test.name))
			router.mu.Unlock()
		}
	})
}

type diskAnswerRouter struct {
	queryRouter
	view *sourceview.View
	file string
}

func (r *diskAnswerRouter) SourceAnswer(ctx context.Context, _ Selection, tool string, args json.RawMessage) (SourceAnswer, error) {
	a, err := r.view.Call(ctx, tool, args)
	if tool == sourceview.ReadAhead && err == nil {
		// If a late answer reopens the file, it will see the second version.
		err = os.WriteFile(r.file, []byte("package p\nfunc A() int { return 3 }\nfunc B() int { return 4 }\n"), 0o600)
	}
	return SourceAnswer{Text: a.Text, CanMiss: a.CanMiss, Failed: a.Failed, Declared: a.Declared, File: a.File}, err
}

func TestLateAnswersUseFilesFromThisCall(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	root := roots[0]
	file := filepath.Join(root, "p.go")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		c.Assert(os.WriteFile(file, []byte("package p\nfunc A() int { return 1 }\nfunc B() int { return 2 }\n"), 0o600), qt.IsNil)
		router := &diskAnswerRouter{
			queryRouter: queryRouter{newCheckoutRouter(roots...)},
			view: &sourceview.View{Root: root, Build: build.Default, MaxFiles: 10,
				Modules: []sourceview.Module{{Directory: root, Path: "example.com/p", GoMod: filepath.Join(root, "go.mod")}}},
			file: file,
		}
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			if params.Name == "go_symbol_source" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return next(ctx, b, params)
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: root})
		defer closeClient()
		answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"search": "ready"}}})
		for i := range 2 {
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool,
				Arguments: map[string]any{"queries": []map[string]any{{"symbol": "A"}, {"symbol": "B"}}}})
			c.Assert(err, qt.IsNil)
			text := answerText(c, result)
			c.Assert(text, qt.Contains, "PARTIAL ANSWER")
			c.Assert(text, qt.Contains, fmt.Sprintf("func A() int { return %d }", 2*i+1))
			c.Assert(text, qt.Contains, fmt.Sprintf("func B() int { return %d }", 2*i+2))
		}
	})
}

// A short request still gives a quick answer a chance to avoid all disk work.
// The request owns each read it does start, even after the engine answers.
func TestReadingEndsWithItsRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		ctx, end := withSourceReserve(ctx)
		located := make(chan struct{})
		close(located)
		var joined atomic.Int32
		router := &aheadRouter{start: time.Now(), read: func(ctx context.Context) {
			<-ctx.Done()
			time.Sleep(time.Millisecond)
			joined.Add(1)
		}}
		project := func(root string) *connection {
			return &connection{router: router, located: located, target: Selection{Root: root}}
		}
		first, second := project("/first"), project("/second")
		_, stop := first.beforeSourceReserve(ctx, "go_search")
		time.Sleep(100 * time.Millisecond)
		stop()
		synctest.Wait()
		c.Assert(router.reads, qt.HasLen, 0)
		_, stopWorkspace := first.beforeSourceReserve(ctx, "go_workspace")
		time.Sleep(1500 * time.Millisecond)
		stopWorkspace()
		synctest.Wait()
		c.Assert(router.reads, qt.HasLen, 0)
		var stops []context.CancelFunc
		for _, owner := range []*connection{first, first, second} {
			_, stopPart := owner.beforeSourceReserve(ctx, "go_search")
			stops = append(stops, stopPart)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		for _, stopPart := range stops {
			stopPart()
		}
		c.Assert(router.reads, qt.HasLen, 2)
		end()
		c.Assert(joined.Load(), qt.Equals, int32(2))
	})
}

// outlineRouter also answers go_symbol_source.
type outlineRouter struct{ *sourceRouter }

func (outlineRouter) SourceTools() []string { return []string{"go_symbol_source"} }

func (r outlineRouter) SourceAnswer(ctx context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error) {
	answer, err := r.sourceRouter.SourceAnswer(ctx, selection, tool, arguments)
	answer.CanMiss, answer.Failed = "", strings.Contains(string(arguments), "absent")
	return answer, err
}

// The declarations in a file need no loaded project. The answer is the same
// before and after the load, and it is complete.
func TestOutlineDoesNotWaitForTheLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := outlineRouter{&sourceRouter{testRouter: &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(40 * time.Second)
			return nil
		}}}}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		call := func(arguments map[string]any) *mcp.CallToolResult {
			t.Helper()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_symbol_source", Arguments: arguments})
			c.Assert(err, qt.IsNil)
			return result
		}
		for range 2 {
			begin := time.Now()
			details, texts := partialDetails(t, call(map[string]any{"file": "a.go"}))
			c.Assert(details, qt.DeepEquals, partial{})
			c.Assert(texts, qt.DeepEquals, []string{`/a go_symbol_source {"file":"a.go"}`})
			c.Assert(call(map[string]any{"file": "absent.go", "symbols": []string{}}).IsError, qt.IsTrue)
			c.Assert(time.Since(begin), qt.Equals, time.Duration(0))
			time.Sleep(time.Minute - time.Since(start))
			synctest.Wait()
		}
		c.Assert(router.asked.Load(), qt.Equals, int32(4))

		// The engine shows code by name and explains a call without a file.
		call(map[string]any{"symbols": []string{"F"}})
		call(map[string]any{})
		c.Assert(router.asked.Load(), qt.Equals, int32(4))
		router.refuse = true
		c.Assert(call(map[string]any{"file": "a.go"}).IsError, qt.IsTrue)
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

// On a busy machine, the checks of a new connection can take longer than the
// first part of a load. The project itself is ready.
func TestSlowConnectionToALoadedProject(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		checks, waits time.Duration
		partial       bool
	}{
		{"slow", partialWait + 3*time.Second, partialWait + 3*time.Second, false},
		{"too slow", time.Minute, loadWait, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := &sourceRouter{loaded: true, testRouter: &testRouter{onInitialize: func(ctx context.Context) error {
					wait(ctx, test.checks)
					return ctx.Err()
				}}}
				client, closeClient := partialClient(t, router)
				start := time.Now()
				result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
				c.Assert(err, qt.IsNil)
				c.Assert(time.Since(start), qt.Equals, test.waits)
				details, _ := partialDetails(t, result)
				c.Assert(details.Basis != "", qt.Equals, test.partial)
				closeClient()
			})
		})
	}
}

// The launcher finds the project while the first call waits already.
func TestLoadedProjectIsTheOneOfTheLookup(t *testing.T) {
	t.Parallel()
	for root, waits := range map[string]time.Duration{"/a": loadWait, "/cold": partialWait} {
		t.Run(root, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := &sourceRouter{loaded: true, testRouter: &testRouter{onInitialize: func(ctx context.Context) error {
					wait(ctx, time.Minute)
					return ctx.Err()
				}}}
				lookup := make(chan Lookup, 1)
				client, closeClient := connectClientTestWithLookup(t, router, Selection{Multi: true, Resilient: true}, lookup,
					mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
				start := time.Now()
				go func() {
					time.Sleep(time.Second)
					lookup <- Lookup{Root: root}
				}()
				result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native"})
				c.Assert(err, qt.IsNil)
				c.Check(time.Since(start), qt.Equals, waits)
				details, _ := partialDetails(t, result)
				c.Assert(details.Basis, qt.Not(qt.Equals), "")
				closeClient()
			})
		})
	}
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

// A tool without a partial answer to this call does not promise one.
func TestRefusalDoesNotNameItsOwnTool(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{refuse: true, testRouter: &testRouter{onInitialize: func(ctx context.Context) error {
			wait(ctx, time.Hour)
			return ctx.Err()
		}}}
		client, closeClient := partialClient(t, router)
		failure, text := callFailure(t, client, "go_native")
		c.Assert(failure.Code, qt.Equals, contract.CodeNotReady)
		c.Assert(text, qt.Contains, "still loading")
		c.Assert(text, qt.Not(qt.Contains), "partial answer")
		closeClient()
	})
}

// Only connections for agents get short answers. Others compare the texts.
func TestAnswersForAgentsAreShort(t *testing.T) {
	t.Parallel()
	code := func(comment string) string {
		return "a.go:\n```go\npackage a\n\n// A is one." + comment + "\ntype A int\n```\n"
	}
	long := code(strings.Repeat(" It goes on.", 1500))
	const note = "This is a short form, because the complete text has 17 KB. Of the comments, it has only first sentences. The source files have the rest.\n"
	for _, test := range []struct {
		name  string
		tool  string
		plain bool
		full  bool
		texts []string
		want  []string
	}{
		{name: "package", tool: "go_package_api", texts: []string{"PARTIAL ANSWER", long, "two"}, want: []string{"PARTIAL ANSWER", note, code(""), "two"}},
		{name: "file", tool: "go_file_context", texts: []string{long}, want: []string{note, code("")}},
		{name: "small", tool: "go_file_context", texts: []string{code(" It is small.")}, want: []string{code(" It is small.")}},
		{name: "unused import", tool: "go_package_api", texts: []string{"a.go:\n```go\npackage a\n\nimport \"os\"\n\nvar A int\n```\n"}, want: []string{"a.go:\n```go\npackage a\n\nvar A int\n```\n"}},
		{name: "other tool", tool: "go_native", texts: []string{long}, want: []string{long}},
		{name: "complete texts", tool: "go_package_api", full: true, texts: []string{long}, want: []string{long}},
		{name: "native connection", tool: "go_package_api", plain: true, texts: []string{long}, want: []string{long}},
	} {
		for _, dispatched := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", test.name, dispatched), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := qt.New(t)
					router := &testRouter{onCall: func(_ context.Context, _ *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
						c.Check(params.Name, qt.Equals, test.tool)
						c.Check(params.Meta[briefKey] == true, qt.Equals, !test.plain && !test.full)
						c.Check(params.Meta["other"], qt.Equals, "kept")
						result := &mcp.CallToolResult{}
						for _, text := range test.texts {
							result.Content = append(result.Content, &mcp.TextContent{Text: text})
						}
						return result, nil
					}}
					client, closeClient := connectClientTestWithLookup(t, router, Selection{Root: "/a", Multi: true, Resilient: !test.plain}, nil,
						mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
					defer closeClient()
					call := &mcp.CallToolParams{Name: test.tool, Arguments: map[string]any{}, Meta: mcp.Meta{"other": "kept"}}
					if test.full {
						call.Meta[briefKey] = false
					}
					if dispatched {
						call.Name, call.Arguments = "goplsd_dispatch", map[string]any{"contextId": "context-b", "tool": test.tool, "arguments": map[string]any{}}
					}
					result, err := client.CallTool(t.Context(), call)
					c.Assert(err, qt.IsNil)
					var texts []string
					for _, content := range result.Content {
						text, ok := content.(*mcp.TextContent)
						c.Assert(ok, qt.IsTrue)
						texts = append(texts, text.Text)
					}
					c.Assert(texts, qt.DeepEquals, test.want)
				})
			})
		}
	}
}

// The source files do not tell which changes a client has seen.
func TestCallWithAMinimumSequenceWaits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := &sourceRouter{testRouter: &testRouter{onInitialize: func(context.Context) error {
			time.Sleep(15 * time.Second)
			return nil
		}}}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Meta: mcp.Meta{MinimumSequenceKey: 1}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.Meta[PartialMetadataKey], qt.IsNil)
		c.Assert(time.Since(start), qt.Equals, 15*time.Second)
		c.Assert(router.asked.Load(), qt.Equals, int32(0))
		closeClient()
	})
}

// Only the loaded project can tell whether it has seen that many changes.
func TestOutlineChecksAMinimumSequence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := outlineRouter{&sourceRouter{testRouter: &testRouter{
			onInitialize: func(context.Context) error {
				time.Sleep(15 * time.Second)
				return nil
			},
			onList: func(minimum uint64) error {
				if minimum > 4 {
					return refusal(contract.CodeTimeout)
				}
				return nil
			},
		}}}
		client, closeClient := partialClient(t, router)
		start := time.Now()
		for _, test := range []struct {
			minimum int
			asked   int32
		}{{4, 1}, {5, 1}, {0, 2}} {
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_symbol_source", Arguments: map[string]any{"file": "a.go"}, Meta: mcp.Meta{MinimumSequenceKey: test.minimum}})
			c.Assert(err, qt.IsNil)
			c.Check(result.IsError, qt.Equals, test.minimum == 5)
			c.Check(router.asked.Load(), qt.Equals, test.asked)
			c.Check(time.Since(start), qt.Equals, 15*time.Second)
		}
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

// The files that the build leaves out complete an answer, but they never spoil
// or delay it for long. Only a resilient connection changes native answers.
func TestAnswerTellsAboutOtherBuilds(t *testing.T) {
	t.Parallel()
	native := func(text string, failed bool) *mcp.CallToolResult {
		return &mcp.CallToolResult{IsError: failed, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	}
	for _, test := range []struct {
		name       string
		result     *mcp.CallToolResult
		other      OtherBuilds
		err        error
		wait       bool
		plain      bool
		want       []string
		wantFailed bool
	}{
		{name: "addition", result: native("one", false), other: OtherBuilds{Text: "two"}, want: []string{"one", "two"}},
		{name: "nothing found", result: native("No symbols found.", false), other: OtherBuilds{Text: "two"}, want: []string{"No symbols found.", "two"}},
		{name: "nothing to add", result: native("one", false), want: []string{"one"}},
		{name: "explained refusal", result: native("no metadata", true), other: OtherBuilds{Text: "two"}, want: []string{"no metadata", "two"}, wantFailed: true},
		{name: "refusal with a better reason", result: native("wrong form", true), other: OtherBuilds{Text: "two", Replaces: true}, want: []string{"two"}, wantFailed: true},
		{name: "answer instead of a refusal", result: native("no metadata", true), other: OtherBuilds{Partial: &SourceAnswer{Text: "two", CanMiss: "types"}},
			want: []string{"PARTIAL ANSWER from the source files, without type information. It can miss types.", "two"}},
		{name: "problem", result: native("one", false), other: OtherBuilds{Text: "two"}, err: refusal(contract.CodeNotReady), want: []string{"one"}},
		{name: "slow", result: native("one", false), wait: true, want: []string{"one"}},
		{name: "native connection", result: native("one", false), other: OtherBuilds{Text: "two"}, plain: true, want: []string{"one"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := &testRouter{
					onCall: func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
						return test.result, nil
					},
					otherBuilds: func(ctx context.Context, tool string, result *mcp.CallToolResult) (OtherBuilds, error) {
						c.Check(tool, qt.Equals, "go_native")
						c.Check(result.Content, qt.DeepEquals, test.result.Content)
						c.Check(result.IsError, qt.Equals, test.result.IsError)
						if test.wait {
							<-ctx.Done()
							return OtherBuilds{}, ctx.Err()
						}
						return test.other, test.err
					},
				}
				client, closeClient := connectClientTestWithLookup(t, router, Selection{Root: "/a", Multi: true, Resilient: !test.plain}, nil,
					mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
				defer closeClient()
				start := time.Now()
				result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Arguments: map[string]any{"query": "x"}})
				c.Assert(err, qt.IsNil)
				c.Assert(time.Since(start) <= otherBuildsWait, qt.IsTrue)
				c.Assert(result.IsError, qt.Equals, test.wantFailed)
				var texts []string
				for _, content := range result.Content {
					text, ok := content.(*mcp.TextContent)
					c.Assert(ok, qt.IsTrue)
					texts = append(texts, text.Text)
				}
				c.Assert(texts, qt.DeepEquals, test.want)
				c.Assert(result.Meta[PartialMetadataKey] != nil, qt.Equals, test.other.Partial != nil)
				c.Assert(result.Meta[MetadataKey], qt.IsNotNil)
			})
		})
	}
}

// Each goplsd query is a new connection. Its answer tells how long the project
// has been loading, not how long the connection has waited.
func TestLoadingTimeOutlivesTheConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		began := time.Now()
		router := &sourceRouter{testRouter: &testRouter{onInitialize: func(ctx context.Context) error {
			contract.ReportLoad(ctx, began)
			contract.ReportLoad(ctx, time.Now()) // A repeated load is not shorter.
			<-ctx.Done()
			return ctx.Err()
		}}}
		time.Sleep(40 * time.Second)
		client, closeClient := partialClient(t, router)
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Arguments: map[string]any{"query": "x"}})
		c.Assert(err, qt.IsNil)
		_, texts := partialDetails(t, result)
		c.Assert(texts[0], qt.Contains, "45 seconds so far")
		_, text := callFailure(t, client, "go_rename_symbol")
		c.Assert(text, qt.Contains, "65 seconds so far")
		result, err = client.CallTool(t.Context(), &mcp.CallToolParams{Name: workspaceStatusToolName})
		c.Assert(err, qt.IsNil)
		c.Assert(answerText(c, result), qt.Contains, `"elapsedMillis":65000`)
		closeClient()
	})
}
