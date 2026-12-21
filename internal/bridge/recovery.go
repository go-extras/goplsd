package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

const workspaceStatusToolName = "goplsd_workspace_status"

// workspaceAttachment is protected by connection.mu. This is the outcome of
// the last attachment, not a claim that the current generation is fresh.
type workspaceAttachment struct {
	State     string            `json:"state"`
	ContextID string            `json:"contextId,omitempty"`
	Failure   *contract.Failure `json:"failure,omitempty"`
	NextStep  string            `json:"nextStep,omitempty"`
}

func workspaceStatusTool() *mcp.Tool {
	return &mcp.Tool{
		Name:        workspaceStatusToolName,
		Description: "Inspect the selected Go workspace attachment. After correcting the reported problem, set retry to true to retry the same selection offline. Other projects remain available through goplsd_dispatch.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"retry": map[string]any{"type": "boolean"}}, "additionalProperties": false},
	}
}

// Leave the outer initialize request alive to deliver the broker catalog and
// recovery instructions even when the SDK uses the whole attachment budget.
func initialAttachment(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := 30 * time.Second
	if end, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(end)/2)
	}
	return context.WithTimeout(ctx, budget)
}

// startWorkspace publishes a lease only after both attachment and native
// initialization succeed. Callers own the sole attempt (initial handshake or
// the degraded -> retrying transition). Broker requests never wait under mu.
func (c *connection) startWorkspace(ctx context.Context, initial bool) (string, workspaceAttachment, error) {
	attach := c.router.Attach
	attempt := ctx
	if initial {
		attach = c.router.AttachInitialization
		var stop context.CancelFunc
		attempt, stop = initialAttachment(ctx)
		defer stop()
	}
	b, err := attach(attempt, c.selection, c.clientID)
	if err == nil && b == nil {
		err = contract.NewError(contract.CodeNotReady, contract.Identity{}, nil)
	}
	var next workspaceAttachment
	var instructions string
	if err == nil && attempt.Err() == nil {
		result, meta, initErr := b.InitializeResult(attempt)
		err = initErr
		if err == nil {
			next = workspaceAttachment{State: "attached", ContextID: meta.Identity.ContextID}
			instructions = result.Instructions
		}
	}
	if initial && ctx.Err() == nil && errors.Is(attempt.Err(), context.DeadlineExceeded) {
		// A late binding must be released. Keep an explicit refusal (including
		// a configuration or permission error) distinct from a timeout.
		if _, typed := errors.AsType[*contract.Error](err); !typed {
			err = contract.NewError(contract.CodeTimeout, contract.Identity{}, context.DeadlineExceeded)
		}
	}
	if err != nil {
		if b != nil {
			if releaseErr := b.Release(); releaseErr != nil {
				return "", workspaceAttachment{}, errors.Join(err, releaseErr)
			}
			b = nil
		}
		failure, ok := errors.AsType[*contract.Error](err)
		if !ok || !recoverable(failure.Data().Code) {
			return "", workspaceAttachment{}, err
		}
		data := failure.Data()
		next = workspaceAttachment{State: "degraded", Failure: &data, NextStep: contract.Remediation(data.Code)}
		instructions = "The selected Go workspace is unavailable. Call goplsd_workspace_status for the reason and recovery steps. Use goplsd_dispatch only with an explicit context."
	}
	c.mu.Lock()
	switch {
	case c.changed:
		err = contract.NewError(contract.CodeStaleGeneration, contract.Identity{}, nil)
	case c.err != nil:
		err = c.err
	case ctx.Err() != nil:
		err = ctx.Err()
	case c.binding != nil:
		err = contract.NewError(contract.CodeNotReady, contract.Identity{}, nil)
	default:
		c.binding, c.workspace = b, next
		c.mu.Unlock()
		return instructions, next, nil
	}
	c.mu.Unlock()
	if b != nil {
		err = errors.Join(err, b.Release())
	}
	return "", workspaceAttachment{}, err
}

func recoverable(code contract.Code) bool {
	switch code {
	case contract.CodeWorkspaceLoadFailed, contract.CodeCacheUnavailable, contract.CodeModuleInputsUnavailable,
		contract.CodeWorkspaceChecksumMissing, contract.CodeResourceExhausted, contract.CodeUnavailableRoot,
		contract.CodeNotReady, contract.CodeOverloaded, contract.CodeBackendFailure, contract.CodeTimeout:
		return true
	}
	return false
}

func (c *connection) workspaceStatus(ctx context.Context, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var args map[string]any
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &args); err != nil || args == nil {
			return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
		}
	}
	retry, valid := args["retry"].(bool)
	if len(args) != 0 && (len(args) != 1 || !valid) {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	c.mu.Lock()
	status := c.workspace
	if retry && status.State == "degraded" {
		c.workspace.State = "retrying"
		c.mu.Unlock()
		_, outcome, err := c.startWorkspace(ctx, false)
		if err != nil {
			c.mu.Lock()
			c.workspace = status
			c.mu.Unlock()
			return nil, err
		}
		status = outcome
		if status.State == "attached" {
			// The binding now belongs to the connection, even if the caller
			// cancels this request. The 2025-11-25 notification uses the
			// serialized writer with its five-second frame deadline.
			if err := c.wire.Write(c.lifetime, &jsonrpc.Request{Method: "notifications/tools/list_changed"}); err != nil {
				return nil, err
			}
		}
	} else {
		c.mu.Unlock()
	}
	if status.State == "" {
		status.State = "inactive"
		status.NextStep = "No default workspace. Use goplsd_contexts and goplsd_dispatch or launch with --root."
	}
	data, err := json.Marshal(status)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}, StructuredContent: status}, nil
}
