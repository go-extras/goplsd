package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// failureCode returns the contract code in the JSON-RPC error data of err.
func failureCode(err error) string {
	rpc, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || len(rpc.Data) == 0 {
		return ""
	}
	var failure contract.Failure
	if json.Unmarshal(rpc.Data, &failure) != nil {
		return ""
	}
	return string(failure.Code)
}

// The engine answers from partial packages and says so, refuses explicitly
// when it cannot load a workspace, and never presents results of an earlier
// snapshot as current.
func TestEngineErrorStatesAndFreshness(t *testing.T) {
	runErrorStatesAndFreshness(t, editorFixtureSetup{embedded: true, sharing: true})
}

// The private backend behaves the same way.
func TestNativeErrorStatesAndFreshness(t *testing.T) {
	runErrorStatesAndFreshness(t, editorFixtureSetup{})
}

func runErrorStatesAndFreshness(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	disk, closeDisk := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeDisk()
	call := func(tool string, arguments map[string]any) (string, manager.Metadata) {
		t.Helper()
		result, err := disk.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s: %s", tool, contentText(result)))
		data, err := json.Marshal(result.GetMeta()[bridge.MetadataKey])
		c.Assert(err, qt.IsNil)
		var metadata manager.Metadata
		c.Assert(json.Unmarshal(data, &metadata), qt.IsNil)
		c.Assert(metadata.Fresh, qt.IsTrue, qt.Commentf("%s: %+v", tool, metadata))
		return contentText(result), metadata
	}
	text, first := call("go_search", map[string]any{"query": "Marker"})
	c.Assert(text, qt.Contains, "DiskMarker")

	// A package with a type error still answers for its valid declarations,
	// and its diagnostics name the error.
	broken := filepath.Join(f.root, "broken.go")
	c.Assert(os.WriteFile(broken, []byte("package fixture\n\nvar Broken = missingName\n\nfunc PartialMarker() {}\n"), 0o600), qt.IsNil)
	text, partial := call("go_search", map[string]any{"query": "Marker"})
	c.Assert(text, qt.Contains, "PartialMarker")
	c.Assert(text, qt.Contains, "DiskMarker")
	c.Assert(partial.Revision, qt.Not(qt.Equals), first.Revision)
	diagnostics, _ := call("go_diagnostics", map[string]any{"files": []string{broken}})
	position := "2:13-2:24"
	if setup.embedded {
		// The private backend counts from zero. The embedded core counts from
		// one, as the other tools do.
		position = "3:14-3:25"
	}
	c.Assert(diagnostics, qt.Contains, position+": [Error] undefined: missingName")

	// After a save, results come from the new snapshot only.
	writeEditorSource(t, f.root, "Save")
	text, saved := call("go_search", map[string]any{"query": "Marker"})
	c.Assert(text, qt.Contains, "SaveMarker")
	c.Assert(text, qt.Not(qt.Contains), "DiskMarker")
	c.Assert(saved.Revision, qt.Not(qt.Equals), partial.Revision)
	c.Assert(saved.Identity.Generation >= partial.Identity.Generation, qt.IsTrue)

	// A workspace whose go.mod cannot be parsed is refused with a contract
	// error instead of an empty answer.
	other := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(other, "go.mod"), []byte("module example.com/unloadable\n\ngo 1.26.11\n\nrequire (\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(other, "a.go"), []byte("package unloadable\n\nfunc UnloadableMarker() {}\n"), 0o600), qt.IsNil)
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: other, Discovery: "none"}}).Error, qt.IsNil)
	session, err := connectNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: other})
	if err == nil {
		defer func() { c.Check(session.Close(), qt.IsNil) }()
		_, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Marker"}})
	}
	c.Assert(err, qt.IsNotNil)
	c.Assert(failureCode(err), qt.Equals, string(contract.CodeWorkspaceLoadFailed), qt.Commentf("%v", err))

	// The loadable worktree is not affected.
	text, _ = call("go_search", map[string]any{"query": "Marker"})
	c.Assert(text, qt.Contains, "SaveMarker")
}
