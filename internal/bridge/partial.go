package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// PartialMetadataKey marks an answer that does not come from the loaded
// project.
const PartialMetadataKey = "go-extras.github.io/goplsd/partial"

// A call with a partial answer waits for the complete one until a load has run
// this long. Most projects with a cache are loaded by then.
const partialWait = 5 * time.Second

// SourceAnswer is an answer from the text of the source files.
type SourceAnswer struct {
	Text string
	// CanMiss names what the complete answer can contain in addition.
	CanMiss string
}

// SourceRouter answers some Go tools while a project is not loaded.
type SourceRouter interface {
	SourceTools() []string
	SourceAnswer(ctx context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error)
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
// tool has one. All other tools wait as before.
func (c *connection) workspaceOrSource(ctx context.Context, params *mcp.CallToolParamsRaw) (Binding, *mcp.CallToolResult, error) {
	if slices.Contains(c.sourceTools(), params.Name) {
		binding, err := c.workspaceBinding(ctx, true)
		if err == nil || ctx.Err() != nil {
			return binding, nil, err
		}
		if result := c.sourceResult(ctx, params); result != nil {
			return nil, result, nil
		}
	}
	binding, err := c.workspaceBinding(ctx, false)
	return binding, nil, err
}

// sourceResult returns nil if the source files do not answer the call. The
// caller then reports the state of the project.
func (c *connection) sourceResult(ctx context.Context, params *mcp.CallToolParamsRaw) *mcp.CallToolResult {
	source, ok := c.router.(SourceRouter)
	c.mu.Lock()
	target, status, started := c.target, c.workspace, c.loadStarted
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
			status.Stage, int(time.Since(started).Seconds()))
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("PARTIAL ANSWER from the source files, without type information. It can miss %s. %s", answer.CanMiss, reason)},
			&mcp.TextContent{Text: answer.Text},
		},
		Meta: mcp.Meta{PartialMetadataKey: details},
	}
}
