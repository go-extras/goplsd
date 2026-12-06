package editor

import (
	"context"
	"encoding/json"

	"github.com/go-extras/goplsd/internal/contract"
)

// Audited against gopls/v0.24.0 internal/server/command.go. These commands only
// inspect managed snapshot state or propose WorkspaceEdits through the guarded
// response/callback paths. They start no independent listeners, external
// programs, or direct writes. Other commands require a separate effect audit.
// change_signature, and the unusedparams fix that calls it, format the
// declaring file with imports resolved from the type-checked package. That step
// is patch P6 of the private backend; stock gopls starts its own Go command.
// extract_to_new_file formats the moved declarations with go/format, picks a
// missing file name in the source directory, and sends a create followed by
// edits of the new file through the validated workspace/applyEdit callback.
func safeCommand(command string) bool {
	switch command {
	case "gopls.views", "gopls.mem_stats", "gopls.workspace_stats", "gopls.list_imports",
		"gopls.add_import", "gopls.modify_tags", "gopls.implement_interface", "gopls.add_test", "gopls.apply_fix",
		"gopls.change_signature", "gopls.extract_to_new_file":
		return true
	default:
		return false
	}
}

type commandInvocation struct {
	Command   string            `json:"command"`
	Arguments []json.RawMessage `json:"arguments"`
}

func safeInvocation(command commandInvocation) bool {
	if !safeCommand(command.Command) {
		return false
	}
	switch command.Command {
	case "gopls.apply_fix", "gopls.change_signature", "gopls.extract_to_new_file":
	default:
		return true
	}
	if len(command.Arguments) != 1 {
		return false
	}
	if command.Command != "gopls.apply_fix" {
		return true
	}
	var args struct{ Fix string }
	if json.Unmarshal(command.Arguments[0], &args) != nil {
		return false
	}
	// Exact finite dispatch in internal/golang/fix.go. unusedparams takes the
	// change-signature path described above.
	switch args.Fix {
	case "fillstruct", "extract_function", "extract_method", "extract_variable", "extract_variable_all",
		"inline_call", "inline_variable", "invert_if_condition", "split_lines", "join_lines",
		"create_undeclared", "stub_missing_interface_method", "stub_missing_called_function", "unusedparams":
		return true
	default:
		return false
	}
}

func commandAllowed(message envelope) bool {
	switch message.Method {
	case "workspace/executeCommand", "command/resolve":
		var command commandInvocation
		return json.Unmarshal(message.Params, &command) == nil && safeInvocation(command)
	case "codeAction/resolve":
		var params struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal(message.Params, &params) != nil {
			return false
		}
		if len(params.Data) == 0 || string(params.Data) == "null" {
			return true
		}
		var command commandInvocation
		return json.Unmarshal(params.Data, &command) == nil && (command.Command == "" || safeInvocation(command))
	default:
		return true
	}
}
func (s *session) refuseCommand(ctx context.Context, message envelope) error {
	s.mu.Lock()
	delete(s.queuedIDs, message.key)
	s.mu.Unlock()
	if len(message.ID) == 0 {
		return s.failure(contract.CodePermissionDenied, nil)
	}
	raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32602, "message": "command is not permitted by the managed backend effect policy", "data": map[string]string{"code": "permission_denied"}}})
	if err != nil {
		return err
	}
	return s.writeDown(ctx, raw)
}
func filterCommands(raw json.RawMessage) (json.RawMessage, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	var capabilities map[string]json.RawMessage
	if err := json.Unmarshal(result["capabilities"], &capabilities); err != nil {
		return nil, err
	}
	if provider, ok := capabilities["executeCommandProvider"]; ok {
		var execution map[string]json.RawMessage
		if err := json.Unmarshal(provider, &execution); err != nil {
			return nil, err
		}
		var commands []string
		if err := json.Unmarshal(execution["commands"], &commands); err != nil {
			return nil, err
		}
		allowed := make([]string, 0, len(commands))
		for _, command := range commands {
			if safeCommand(command) {
				allowed = append(allowed, command)
			}
		}
		filtered, err := json.Marshal(allowed)
		if err != nil {
			return nil, err
		}
		execution["commands"] = filtered
		capabilities["executeCommandProvider"], err = json.Marshal(execution)
		if err != nil {
			return nil, err
		}
	}
	var err error
	result["capabilities"], err = json.Marshal(capabilities)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
