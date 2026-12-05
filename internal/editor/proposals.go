package editor

import (
	"bytes"
	"encoding/json"

	"github.com/go-extras/goplsd/internal/editguard"
)

func resultEditKind(message envelope) string {
	switch message.Method {
	case "textDocument/rename", "workspace/willCreateFiles", "workspace/willRenameFiles", "workspace/willDeleteFiles":
		return "workspace"
	case "workspace/executeCommand":
		var command commandInvocation
		if json.Unmarshal(message.Params, &command) == nil && (command.Command == "gopls.apply_fix" || command.Command == "gopls.change_signature") {
			return "workspace"
		}
	case "codeAction/resolve":
		return "action"
	case "textDocument/codeAction":
		return "actions"
	}
	return ""
}

func (s *session) validateResultEdits(request requestState, raw json.RawMessage) error {
	policy := s.policy(request.inventory, "editor:"+s.info.Handle)
	validate := func(edit json.RawMessage) error {
		if len(edit) == 0 || bytes.Equal(edit, []byte("null")) {
			return nil
		}
		_, err := editguard.ValidateWorkspaceEdit(s.ctx, policy, edit, request.documents)
		return err
	}
	if request.editKind == "workspace" {
		return validate(raw)
	}
	var actions []struct {
		Edit json.RawMessage `json:"edit"`
	}
	if request.editKind == "action" {
		actions = append(actions, struct {
			Edit json.RawMessage `json:"edit"`
		}{})
		if err := json.Unmarshal(raw, &actions[0]); err != nil {
			return err
		}
	} else if err := json.Unmarshal(raw, &actions); err != nil {
		return err
	}
	for _, action := range actions {
		if err := validate(action.Edit); err != nil {
			return err
		}
	}
	return nil
}
