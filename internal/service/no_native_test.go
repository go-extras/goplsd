package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// The required MCP, cross-project and LSP workloads run with no backend
// executable. The engine factory counts the sessions it opened, no backend
// pool exists, and a gopls placed first on PATH is never launched.
func TestEngineWorkloadsRunWithoutNativeBackend(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	c.Assert(f.pool, qt.IsNil)
	sibling := t.TempDir()
	for _, name := range []string{"go.mod", "api.go", "external.go"} {
		data, err := os.ReadFile(filepath.Join(f.root, name)) // #nosec G304 -- the test copies its own fixture.
		c.Assert(err, qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(sibling, name), data, 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
	}
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: sibling, Discovery: "none"}}).Error, qt.IsNil)

	// MCP tools on both worktrees.
	api := filepath.Join(f.root, "api.go")
	for _, root := range []string{f.root, sibling} {
		session, closeSession := nativeClient(t, ctx, f.runtimeDir, root)
		for _, call := range []struct {
			tool      string
			arguments map[string]any
			want      string
		}{
			{"go_search", map[string]any{"query": "Marker"}, "DiskMarker"},
			{"go_diagnostics", map[string]any{"files": []string{filepath.Join(root, "api.go")}}, ""},
			{"go_symbol_references", map[string]any{"file": filepath.Join(root, "api.go"), "symbol": "DiskMarker"}, "api.go"},
			{"go_file_context", map[string]any{"file": filepath.Join(root, "api.go")}, "api.go"},
			{"go_package_api", map[string]any{"packagePaths": []string{"example.com/editorfixture"}}, "DiskMarker"},
			{"go_workspace", map[string]any{}, "example.com/editorfixture"},
		} {
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.arguments})
			c.Assert(err, qt.IsNil)
			c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s: %s", call.tool, contentText(result)))
			c.Assert(contentText(result), qt.Contains, call.want, qt.Commentf("%s", call.tool))
		}
		closeSession()
	}

	// Cross-project search over both contexts.
	choices, err := f.s.Choices(ctx, "")
	c.Assert(err, qt.IsNil)
	var ids []string
	for _, choice := range choices {
		ids = append(ids, choice.ContextID)
	}
	c.Assert(ids, qt.HasLen, 2)
	multi, closeMulti := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Multi: true})
	searched, err := multi.CallTool(ctx, &mcp.CallToolParams{Name: bridge.SearchTool,
		Arguments: bridge.SearchParams{Operation: bridge.SearchOperation, ContextIDs: ids, Query: "DiskMarker"}})
	c.Assert(err, qt.IsNil)
	c.Assert(searched.IsError, qt.IsFalse)
	encoded, err := json.Marshal(searched.StructuredContent)
	c.Assert(err, qt.IsNil)
	var report bridge.SearchReport
	c.Assert(json.Unmarshal(encoded, &report), qt.IsNil)
	c.Assert(report.Complete, qt.IsTrue)
	closeMulti()

	// LSP requests from an editor.
	editorClient, _, _ := openEditor(t, ctx, f, "editor", "Alpha")
	uri := keeper.FileURI(api)
	for _, request := range []struct {
		method string
		params map[string]any
		want   string
	}{
		{"textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 3, "character": 15}}, `"line":2`},
		{"textDocument/hover", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 2, "character": 7}}, "AlphaMarker"},
		{"textDocument/references", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 2, "character": 7}, "context": map[string]bool{"includeDeclaration": true}}, "api.go"},
		{"textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 3, "character": 13}}, "AlphaMarker"},
	} {
		var result json.RawMessage
		c.Assert(editorClient.Call(ctx, request.method, request.params, &result), qt.IsNil, qt.Commentf("%s", request.method))
		c.Assert(string(result), qt.Contains, request.want, qt.Commentf("%s", request.method))
	}

	// Every session came from the engine factory, and no backend ran.
	status, ok := f.s.backendStatus().(map[string]any)
	c.Assert(ok, qt.IsTrue)
	c.Assert(status["engine"], qt.Equals, "embedded")
	sessions, ok := status["sessions"].(map[string]int64)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%#v", status))
	c.Assert(sessions["opened"] >= 2, qt.IsTrue, qt.Commentf("%v", sessions))
	c.Assert(sessions["editors"] >= 1, qt.IsTrue, qt.Commentf("%v", sessions))
	if f.sentinel != "" {
		_, err := os.Stat(f.sentinel)
		c.Assert(os.IsNotExist(err), qt.IsTrue)
	}
}
