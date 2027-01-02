package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/sourceview"
)

// PartialMetadataKey marks an answer that does not come from the loaded
// project.
const PartialMetadataKey = "go-extras.github.io/goplsd/partial"

// A call with a partial answer waits for the complete one until a load has run
// this long. Most projects with a cache are loaded by then.
const partialWait = 5 * time.Second

// A call keeps a quarter of its time for a partial answer if the complete one
// takes too long, but not more than this.
const maxSourceReserve = 8 * time.Second

type sourceReserveKey struct{}

// One request owns the speculative reads, including those for other projects
// visited by its questions. A visit has its own connection.
type sourceReserve struct {
	until time.Time
	ctx   context.Context
	reads sync.WaitGroup

	mu      sync.Mutex
	started map[*connection]bool
}

// withSourceReserve fixes the end of the time for complete answers. All
// questions of a request share it, also those that begin late.
func withSourceReserve(ctx context.Context) (context.Context, func()) {
	if ctx.Value(sourceReserveKey{}) != nil {
		return ctx, func() {}
	}
	ctx, release := sourceview.WithReading(ctx)
	ahead, cancel := context.WithCancel(ctx)
	r := &sourceReserve{ctx: ahead}
	if end, ok := ctx.Deadline(); ok {
		r.until = end.Add(-min(maxSourceReserve, time.Until(end)/4))
	}
	return context.WithValue(ctx, sourceReserveKey{}, r), func() {
		// All questions have stopped their timers. A read that already
		// started must finish before the source directories can close.
		cancel()
		r.reads.Wait()
		release()
	}
}

// beforeSourceReserve gives the engine its part of the call. A slow question
// starts reading the files up to eight seconds before it needs them. Wait at
// least half of the remaining engine time even on short calls.
func (c *connection) beforeSourceReserve(ctx context.Context, tool string) (context.Context, context.CancelFunc) {
	r, ok := ctx.Value(sourceReserveKey{}).(*sourceReserve)
	if !ok || r.until.IsZero() {
		return ctx, func() {}
	}
	engine, cancel := context.WithDeadline(ctx, r.until)
	left := time.Until(r.until)
	if left <= 0 || tool == "go_workspace" { // The workspace description needs no files.
		return engine, cancel
	}
	r.reads.Add(1)
	timer := time.AfterFunc(left-min(maxSourceReserve, left/2), func() {
		defer r.reads.Done()
		if engine.Err() == nil {
			r.readAhead(c)
		}
	})
	return engine, func() {
		cancel()
		if timer.Stop() {
			r.reads.Done()
		}
	}
}

func (r *sourceReserve) readAhead(c *connection) {
	r.mu.Lock()
	if r.started[c] {
		r.mu.Unlock()
		return
	}
	if r.started == nil {
		r.started = make(map[*connection]bool)
	}
	r.started[c] = true
	r.mu.Unlock()
	// Use the request's lifetime. Other questions may need these files
	// even after this question has a complete answer.
	if _, err := c.sourceAnswerWithin(r.ctx, 2*maxSourceReserve, &mcp.CallToolParamsRaw{Name: sourceview.ReadAhead}); err != nil {
		return // The question itself can still list and read the files.
	}
}

// outlineTool also lists the declarations of a file, if a call has no symbols.
const outlineTool = "go_symbol_source"

// SourceAnswer is an answer from the text of the source files.
type SourceAnswer struct {
	Text string
	// CanMiss names what the complete answer can contain in addition. It is
	// empty if this is the complete answer.
	CanMiss string
	// Failed says that Text tells what is wrong with the call.
	Failed bool
	// Declared has the declarations at the positions that a call names.
	Declared []sourceview.Declared
	File     string // whose declarations the answer lists, as an absolute path
}

// SourceRouter answers some Go tools while a project is not loaded.
type SourceRouter interface {
	SourceTools() []string
	SourceAnswer(ctx context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error)
	// Loaded reports whether the project of a selection is ready for other
	// clients. A new connection then only waits for its checks.
	Loaded(ctx context.Context, selection Selection) bool
}

// BuildBinding tells what an answer of the engine leaves out, because the
// engine knows only one platform and one set of build tags. It also explains
// a call without an answer.
type BuildBinding interface {
	OtherBuilds(ctx context.Context, meta manager.Metadata, tool string, arguments json.RawMessage, result *mcp.CallToolResult) (OtherBuilds, error)
}

// OtherBuilds is a text to append to an answer, or an answer from the source
// files in place of a refusal.
type OtherBuilds struct {
	Text    string
	Partial *SourceAnswer
	// Replaces is set if Text explains a refusal better than the engine does.
	Replaces bool
}

// otherBuildsWait bounds the time that the files outside the build can add to
// a finished answer.
const otherBuildsWait = 5 * time.Second

// addOtherBuilds completes an answer. A problem with these files never spoils
// the answer itself.
func addOtherBuilds(ctx context.Context, binding Binding, meta manager.Metadata, params *mcp.CallToolParamsRaw, result *mcp.CallToolResult) *mcp.CallToolResult {
	source, ok := binding.(BuildBinding)
	if !ok || result == nil {
		return result
	}
	ctx, cancel := context.WithTimeout(ctx, min(otherBuildsWait, patience(ctx)))
	defer cancel()
	other, err := source.OtherBuilds(ctx, meta, params.Name, params.Arguments, result)
	if err != nil || other.Text == "" && other.Partial == nil {
		return result
	}
	completed := *result
	if other.Partial != nil {
		completed.IsError = false
		completed.Meta = maps.Clone(result.Meta)
		if completed.Meta == nil {
			completed.Meta = mcp.Meta{}
		}
		completed.Meta[PartialMetadataKey] = partial{Basis: "source files", CanMiss: other.Partial.CanMiss, State: stateAttached}
		completed.Content = []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("PARTIAL ANSWER from the source files, without type information. It can miss %s.", other.Partial.CanMiss)},
			&mcp.TextContent{Text: other.Partial.Text},
		}
		return &completed
	}
	completed.Content = []mcp.Content{&mcp.TextContent{Text: other.Text}}
	if !other.Replaces || !result.IsError {
		completed.Content = slices.Concat(result.Content, completed.Content)
	}
	return &completed
}

// partial tells a program what the first lines of the answer tell a reader.
type partial struct {
	Basis            string            `json:"basis"`
	CanMiss          string            `json:"canMiss"`
	State            string            `json:"state"`
	Stage            string            `json:"stage,omitempty"`
	Failure          *contract.Failure `json:"failure,omitempty"`
	RetryAfterMillis int64             `json:"retryAfterMillis,omitempty"`
}

// sourceTools returns the Go tools with a partial answer.
func (c *connection) sourceTools() []string {
	if source, ok := c.router.(SourceRouter); ok {
		return source.SourceTools()
	}
	return nil
}

// workspaceOrSource returns the loaded workspace. If that takes too long or
// fails, it returns an answer from the source files instead, provided that the
// tool has one. All other tools wait as before, and so does a call that needs
// a minimum sequence: only a loaded project counts the changes that it has seen.
func (c *connection) workspaceOrSource(ctx context.Context, params *mcp.CallToolParamsRaw, minimum uint64) (Binding, *mcp.CallToolResult, error) {
	if asksForOutline(params) {
		if minimum != 0 {
			if err := c.awaitSequence(ctx, params.Name, minimum); err != nil {
				return nil, nil, err
			}
		}
		if result, err := c.outline(ctx, params); result != nil || err != nil {
			return nil, result, err
		}
	}
	if minimum == 0 && slices.Contains(c.sourceTools(), params.Name) {
		binding, err := c.workspaceBinding(ctx, params.Name, true)
		if err == nil || ctx.Err() != nil {
			return binding, nil, err
		}
		if result := c.sourceResult(ctx, params); result != nil {
			return nil, result, nil
		}
	}
	binding, err := c.workspaceBinding(ctx, params.Name, false)
	return binding, nil, err
}

// asksForOutline reports whether a call wants to know what a file or a package
// declares, or what is at positions such as cli.go:133. The engine does not
// know these forms of the call.
func asksForOutline(params *mcp.CallToolParamsRaw) bool {
	var arguments struct {
		Symbols []string `json:"symbols"`
		File    string   `json:"file"`
	}
	return params.Name == outlineTool && json.Unmarshal(params.Arguments, &arguments) == nil &&
		(len(arguments.Symbols) == 0 && arguments.File != "" || sourceview.Positions(arguments.Symbols) != nil)
}

// awaitSequence waits for the loaded project, which checks the sequence. It
// fails if the project has not seen that many changes.
func (c *connection) awaitSequence(ctx context.Context, tool string, minimum uint64) error {
	binding, err := c.workspaceBinding(ctx, tool, false)
	if err != nil {
		return err
	}
	_, _, err = binding.ListTools(ctx, &mcp.ListToolsParams{}, minimum)
	return err
}

// outline answers such a call. The saved files have the complete answer, so it
// does not matter whether the project is loaded. The result is nil if there is
// no project.
func (c *connection) outline(ctx context.Context, params *mcp.CallToolParamsRaw) (*mcp.CallToolResult, error) {
	answer, err := c.sourceAnswer(ctx, params)
	if answer == nil || err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{IsError: answer.Failed, Content: []mcp.Content{&mcp.TextContent{Text: answer.Text}}}, nil
}

// expectsSource reports whether another call of sourceAnswer can have an answer
// after one without a project. The launcher can select it at any time.
func (c *connection) expectsSource() bool {
	if _, ok := c.router.(SourceRouter); !ok {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	select {
	case <-c.located:
		return c.target.selected()
	default:
		return true
	}
}

// sourceAnswer returns nil if there is no project.
func (c *connection) sourceAnswer(ctx context.Context, params *mcp.CallToolParamsRaw) (*SourceAnswer, error) {
	return c.sourceAnswerWithin(ctx, patience(ctx), params)
}

func (c *connection) sourceAnswerWithin(ctx context.Context, limit time.Duration, params *mcp.CallToolParamsRaw) (*SourceAnswer, error) {
	source, ok := c.router.(SourceRouter)
	if !ok {
		return nil, nil
	}
	if err := c.awaitTarget(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	target, selected := c.target, c.err == nil && c.target.selected()
	c.mu.Unlock()
	if !selected {
		return nil, nil
	}
	reading, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	answer, err := source.SourceAnswer(reading, target, params.Name, params.Arguments)
	if err != nil {
		if blocked := c.blockedAccess(ctx); blocked != nil {
			return nil, blocked
		}
		return nil, err
	}
	return &answer, nil
}

// lateResult answers a call from the source files after the loaded project has
// used up its time. It returns nil if the source files do not answer the call.
func (c *connection) lateResult(ctx context.Context, params *mcp.CallToolParamsRaw) *mcp.CallToolResult {
	limit := maxSourceReserve
	if end, ok := ctx.Deadline(); ok {
		limit = time.Until(end) * 9 / 10 // The rest is for the delivery.
	}
	answer, err := c.sourceAnswerWithin(ctx, limit, params)
	if answer == nil || err != nil || answer.Failed {
		return nil
	}
	return partialResult(*answer, partial{Basis: "source files", CanMiss: answer.CanMiss, State: stateAttached, RetryAfterMillis: retryAfter.Milliseconds()},
		"The complete answer took too long. Repeat the same call later for it: goplsd keeps what it has loaded, so the next call is usually faster.")
}

func partialResult(answer SourceAnswer, details partial, reason string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("PARTIAL ANSWER from the source files, without type information. It can miss %s. %s", answer.CanMiss, reason)},
			&mcp.TextContent{Text: answer.Text},
		},
		Meta: mcp.Meta{PartialMetadataKey: details},
	}
}

// sourceResult returns nil if the source files do not answer the call. The
// caller then reports the state of the project.
func (c *connection) sourceResult(ctx context.Context, params *mcp.CallToolParamsRaw) *mcp.CallToolResult {
	source, ok := c.router.(SourceRouter)
	c.mu.Lock()
	target, status, began := c.target, c.workspace, c.loadBegan
	ok = ok && c.err == nil && target.selected() && (status.State == stateLoading || status.State == stateDegraded)
	c.mu.Unlock()
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, patience(ctx))
	defer cancel()
	answer, err := source.SourceAnswer(ctx, target, params.Name, params.Arguments)
	if err != nil {
		return nil
	}
	details := partial{Basis: "source files", CanMiss: answer.CanMiss, State: status.State, Failure: status.Failure}
	var reason string
	if status.State == stateDegraded {
		reason = contract.NewWorkspaceUnavailable(*status.Failure, status.NextStep).Data().Message
	} else {
		details.Stage, details.RetryAfterMillis = status.Stage, retryAfter.Milliseconds()
		reason = fmt.Sprintf("The Go project is still loading (%s, %d seconds so far). Repeat the same call later for the complete answer.",
			status.Stage, int(time.Since(began).Seconds()))
	}
	if err := c.blockedAccess(ctx); err != nil {
		failure := safeFailure(err)
		reason, details.Failure = failure.Message, &failure
	}
	return partialResult(answer, details, reason)
}
