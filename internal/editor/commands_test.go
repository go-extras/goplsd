package editor

import (
	"encoding/json"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestAuditedProposalCommandsAndFixSubtypes(t *testing.T) {
	c := qt.New(t)
	for _, command := range []string{"gopls.add_import", "gopls.modify_tags", "gopls.implement_interface", "gopls.add_test", "gopls.list_imports"} {
		c.Assert(safeInvocation(commandInvocation{Command: command}), qt.IsTrue)
	}
	location := encoded(t, map[string]any{"uri": "file:///p/a.go", "range": map[string]any{}})
	c.Assert(safeInvocation(commandInvocation{Command: "gopls.extract_to_new_file", Arguments: []json.RawMessage{location}}), qt.IsTrue)
	for _, args := range [][]json.RawMessage{nil, {location, location}} {
		c.Assert(safeInvocation(commandInvocation{Command: "gopls.extract_to_new_file", Arguments: args}), qt.IsFalse)
	}
	signature := encoded(t, map[string]any{"Location": map[string]any{}, "NewParams": []any{1}, "ResolveEdits": true})
	c.Assert(safeInvocation(commandInvocation{Command: "gopls.change_signature", Arguments: []json.RawMessage{signature}}), qt.IsTrue)
	for _, args := range [][]json.RawMessage{nil, {signature, signature}} {
		c.Assert(safeInvocation(commandInvocation{Command: "gopls.change_signature", Arguments: args}), qt.IsFalse)
	}
	fixes := []string{"fillstruct", "extract_function", "extract_method", "extract_variable", "extract_variable_all", "inline_call", "inline_variable", "invert_if_condition", "split_lines", "join_lines", "create_undeclared", "stub_missing_interface_method", "stub_missing_called_function", "unusedparams"}
	for _, fix := range fixes {
		c.Assert(safeInvocation(commandInvocation{Command: "gopls.apply_fix", Arguments: []json.RawMessage{encoded(t, map[string]any{"Fix": fix})}}), qt.IsTrue)
	}
	for _, fix := range []string{"change_signature", "extract_to_new_file", "unknown", "", "Extract_variable"} {
		c.Assert(safeInvocation(commandInvocation{Command: "gopls.apply_fix", Arguments: []json.RawMessage{encoded(t, map[string]any{"Fix": fix})}}), qt.IsFalse)
	}
	for _, args := range [][]json.RawMessage{nil, {json.RawMessage(`"invalid"`)}, {json.RawMessage(`{"Fix":"fillstruct"}`), json.RawMessage(`{}`)}} {
		c.Assert(safeInvocation(commandInvocation{Command: "gopls.apply_fix", Arguments: args}), qt.IsFalse)
	}
	for _, method := range []string{"workspace/executeCommand", "command/resolve", "codeAction/resolve"} {
		for _, fix := range []string{"fillstruct", "unusedparams", "extract_to_new_file"} {
			var params any = map[string]any{"command": "gopls.apply_fix", "arguments": []any{map[string]any{"fix": fix}}}
			if method == "codeAction/resolve" {
				params = map[string]any{"title": "action", "data": params}
			}
			c.Assert(commandAllowed(envelope{Method: method, Params: encoded(t, params)}), qt.Equals, fix != "extract_to_new_file")
		}
		var params any = map[string]any{"command": "gopls.change_signature", "arguments": []any{map[string]any{"NewParams": []any{0}}}}
		if method == "codeAction/resolve" {
			params = map[string]any{"title": "Remove unused parameter", "data": params}
		}
		c.Assert(commandAllowed(envelope{Method: method, Params: encoded(t, params)}), qt.IsTrue)
	}
}

func TestSafeApplyFixRetainsVersionedEditsAndRefusesWrongVersion(t *testing.T) {
	for _, test := range []struct {
		name   string
		params map[string]any
	}{
		{"extract_variable", map[string]any{"command": "gopls.apply_fix", "arguments": []any{map[string]any{"Fix": "extract_variable", "ResolveEdits": true}}}},
		{"unusedparams", map[string]any{"command": "gopls.apply_fix", "arguments": []any{map[string]any{"Fix": "unusedparams", "ResolveEdits": true}}}},
		{"change_signature", map[string]any{"command": "gopls.change_signature", "arguments": []any{map[string]any{"NewParams": []any{0}, "ResolveEdits": true}}}},
	} {
		t.Run(test.name, func(t *testing.T) { checkResolvedEditVersions(t, test.params) })
	}
}

func checkResolvedEditVersions(t *testing.T, params map[string]any) {
	c := qt.New(t)
	f := proxy(t)
	uri := watch.PathURI(filepath.Join(f.session.spec.Root, "source.go"))
	c.Assert(change(t, f.session, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 5, "text": "package fixture\n"}}), qt.IsNil)
	for _, version := range []int{5, 4} {
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": version, "method": "workspace/executeCommand", "params": params})
		request := receive(t, f.backend, f.backendReader)
		c.Assert(request.Method, qt.Equals, "workspace/executeCommand")
		if version == 4 {
			// gopls finishes a command after $/cancelRequest; its late result is
			// validated like any other.
			send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": version}})
			c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "$/cancelRequest")
		}
		edit := map[string]any{"documentChanges": []any{map[string]any{"textDocument": map[string]any{"uri": uri, "version": version}, "edits": []any{map[string]any{"range": map[string]any{"start": point{0, 8}, "end": point{0, 15}}, "newText": "renamed"}}}}}
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": version, "result": edit})
		result := receive(t, f.editor, f.editorReader)
		if version == 5 {
			c.Assert(string(result.Result), qt.JSONEquals, edit)
			c.Assert(result.Error, qt.HasLen, 0)
		} else {
			c.Assert(string(result.Error), qt.Contains, "workspace/version validation")
			c.Assert(result.Result, qt.HasLen, 0)
		}
	}
}

func TestSignatureProposalRespectsResultLimit(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	uri := watch.PathURI(filepath.Join(f.session.spec.Root, "source.go"))
	c.Assert(change(t, f.session, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 5, "text": "package fixture\n"}}), qt.IsNil)
	edit := map[string]any{"documentChanges": []any{map[string]any{"textDocument": map[string]any{"uri": uri, "version": 5}, "edits": []any{map[string]any{"range": map[string]any{"start": point{0, 8}, "end": point{0, 15}}, "newText": "renamed"}}}}}
	size := len(encoded(t, edit))
	for _, limit := range []int{size, size - 1} {
		// Set before the request reaches the proxy workers.
		f.session.registry.limits.MaxResultBytes = limit
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": limit, "method": "workspace/executeCommand", "params": map[string]any{"command": "gopls.change_signature", "arguments": []any{map[string]any{"NewParams": []any{0}, "ResolveEdits": true}}}})
		receive(t, f.backend, f.backendReader)
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": limit, "result": edit})
		result := receive(t, f.editor, f.editorReader)
		if limit == size {
			c.Assert(string(result.Result), qt.JSONEquals, edit)
		} else {
			c.Assert(string(result.Error), qt.Contains, "workspace/version validation")
			c.Assert(result.Result, qt.HasLen, 0)
		}
	}
}

func TestCodeActionResultsCannotExposeForeignEditProposals(t *testing.T) {
	for _, method := range []string{"textDocument/codeAction", "codeAction/resolve"} {
		t.Run(method, func(t *testing.T) {
			c := qt.New(t)
			f := proxy(t)
			send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": map[string]any{}})
			receive(t, f.backend, f.backendReader)
			uri := watch.PathURI(filepath.Join(t.TempDir(), "foreign.go"))
			var result any = map[string]any{"title": "foreign", "edit": map[string]any{"changes": map[string]any{uri: []any{map[string]any{"range": map[string]any{"start": point{0, 0}, "end": point{0, 0}}, "newText": "foreign"}}}}}
			if method == "textDocument/codeAction" {
				result = []any{result}
			}
			send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
			response := receive(t, f.editor, f.editorReader)
			c.Assert(string(response.Error), qt.Contains, "workspace/version validation")
			c.Assert(response.Result, qt.HasLen, 0)
		})
	}
}
