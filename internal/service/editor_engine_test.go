package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/engine"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// The index, a saved-file agent and an editor of one checkout read its files
// once. On Linux, the first look also starts the watches, and nobody walks the
// checkout again.
func TestEngineUsersOfACheckoutReadItOnce(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}}})
	indexed, closeIndexed := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	defer closeIndexed()
	path, err := project.CanonicalPath(filepath.Join(f.root, "api.go"))
	c.Assert(err, qt.IsNil)
	arguments := map[string]any{"uri": watch.PathURI(path), "byteOffset": strings.LastIndex(editorSource("Disk"), "DiskMarker")}
	c.Assert(callIndexedTool(t, ctx, indexed, indexDefinition, arguments).Locations, qt.HasLen, 1)
	disk, closeDisk := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeDisk()
	c.Assert(nativeText(t, ctx, disk, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "DiskMarker")
	client, _, abort := openEditor(t, ctx, f, "editor", "Disk")
	defer abort()
	var locations json.RawMessage
	c.Assert(client.Call(ctx, "textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": keeper.FileURI(filepath.Join(f.root, "api.go"))},
		"position":     map[string]int{"line": 3, "character": 15}}, &locations), qt.IsNil)
	c.Assert(string(locations), qt.Contains, `"line":2`)

	sessions := f.s.editors.List()
	c.Assert(sessions, qt.HasLen, 1)
	status := f.s.manager.Status()
	if runtime.GOOS != "linux" {
		c.Assert(status.IndexedInventoryScans >= sessions[0].DiskScans, qt.IsTrue)
		return
	}
	for _, watched := range status.Contexts {
		if watched.FullScans == watch.FullScansFilesystem {
			t.Skip("the system cannot watch this directory")
		}
	}
	c.Assert(status.IndexedInventoryScans, qt.Equals, uint64(1))
	c.Assert(sessions[0].DiskScans, qt.Equals, uint64(0))
}

// Two editors with different buffers of one file, an agent attached to one
// of them, saved-file agents and an editor of an identical sibling worktree
// share one engine with package sharing. Each sees only its own state; an
// invalid buffer blocks nobody else; completion follows the editor's
// document version; closing a document returns its editor to the saved
// file; and an external save reaches only the worktree it changed.
func TestEngineEditorsOnSharedState(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	sibling := t.TempDir()
	for _, name := range []string{"go.mod", "api.go", "external.go"} {
		data, err := os.ReadFile(filepath.Join(f.root, name)) // #nosec G304 -- the test copies its own fixture.
		c.Assert(err, qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(sibling, name), data, 0o600), qt.IsNil) // #nosec G703 -- the names are the fixture's fixed files.
	}
	added := f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: sibling, Discovery: "none"}})
	c.Assert(added.Error, qt.IsNil)
	before := engine.ReadStats()

	alpha, alphaInfo, abortAlpha := openEditor(t, ctx, f, "editor A", "Alpha")
	defer abortAlpha()
	beta, betaInfo, abortBeta := openEditor(t, ctx, f, "editor B", "Beta")
	defer abortBeta()
	siblingEditor, _, abortSibling := openEditorAt(t, ctx, f, sibling, "editor C", "Sibling")
	defer abortSibling()
	a, closeA := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: alphaInfo.Handle})
	defer closeA()
	b, closeB := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: betaInfo.Handle})
	defer closeB()
	disk, closeDisk := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeDisk()
	siblingDisk, closeSiblingDisk := nativeClient(t, ctx, f.runtimeDir, sibling)
	defer closeSiblingDisk()

	// Each agent answers within the deadline and sees exactly one marker.
	expectMarker := func(name string, session *mcp.ClientSession, want string) {
		t.Helper()
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		result := nativeText(t, callCtx, session, "go_search", map[string]any{"query": "Marker"})
		c.Assert(result, qt.Contains, want+"Marker", qt.Commentf("%s: %s", name, result))
		for _, other := range []string{"Alpha", "Beta", "Sibling", "Disk", "Save"} {
			if other != want {
				c.Assert(result, qt.Not(qt.Contains), other+"Marker", qt.Commentf("%s", name))
			}
		}
	}
	expectMarker("alpha agent", a, "Alpha")
	expectMarker("beta agent", b, "Beta")
	expectMarker("saved-file agent", disk, "Disk")
	expectMarker("sibling saved-file agent", siblingDisk, "Disk")

	uri := keeper.FileURI(filepath.Join(f.root, "api.go"))
	siblingURI := keeper.FileURI(filepath.Join(sibling, "api.go"))
	notifyDocument := func(client *keeper.Client, method string, params map[string]any) {
		t.Helper()
		c.Assert(client.Notify(ctx, method, params), qt.IsNil)
		// The separate MCP connection can race an unprocessed notification.
		// A response on the same LSP stream follows the document transition.
		// Use a saved, unchanged file so the probe also works during a syntax error.
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var result json.RawMessage
		stable := keeper.FileURI(filepath.Join(f.root, "external.go"))
		c.Assert(client.Call(callCtx, "textDocument/documentSymbol",
			map[string]any{"textDocument": map[string]any{"uri": stable}}, &result), qt.IsNil, qt.Commentf("%s", method))
		c.Assert(string(result), qt.Contains, "BeforeSignal")
	}
	change := func(client *keeper.Client, uri string, version int, text string) {
		t.Helper()
		notifyDocument(client, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": version},
			"contentChanges": []map[string]string{{"text": text}}})
	}
	definition := func(name string, client *keeper.Client, uri string) {
		t.Helper()
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var result json.RawMessage
		started := time.Now()
		c.Assert(client.Call(callCtx, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri},
			"position": map[string]int{"line": 3, "character": 15}}, &result), qt.IsNil, qt.Commentf("%s after %s", name, time.Since(started)))
		c.Assert(string(result), qt.Contains, `"line":2`, qt.Commentf("%s", name))
	}

	// Beta's buffer becomes invalid. Its own agent reports the error; the
	// other editor, the sibling worktree and the saved-file agents keep
	// answering and do not see it.
	change(beta, uri, 2, "package fixture\n\nfunc BetaMarker( {\n")
	c.Assert(nativeText(t, ctx, b, "go_diagnostics", map[string]any{"files": []string{filepath.Join(f.root, "api.go")}}), qt.Contains, "expected")
	definition("alpha", alpha, uri)
	definition("sibling", siblingEditor, siblingURI)
	c.Assert(nativeText(t, ctx, a, "go_diagnostics", map[string]any{"files": []string{filepath.Join(f.root, "api.go")}}), qt.Not(qt.Contains), "expected")
	expectMarker("alpha agent", a, "Alpha")
	expectMarker("saved-file agent", disk, "Disk")
	expectMarker("sibling saved-file agent", siblingDisk, "Disk")

	// Completion follows Alpha's document version.
	completion := func(client *keeper.Client) string {
		t.Helper()
		var result json.RawMessage
		c.Assert(client.Call(ctx, "textDocument/completion", map[string]any{"textDocument": map[string]any{"uri": uri},
			"position": map[string]int{"line": 5, "character": len("func Later() { Alph")}}, &result), qt.IsNil)
		return string(result)
	}
	change(alpha, uri, 2, editorSource("Alpha")+"func AlphaFresh() {}\nfunc Later() { Alph }\n")
	c.Assert(completion(alpha), qt.Contains, "AlphaFresh")
	change(alpha, uri, 3, editorSource("Alpha")+"func AlphaOther() {}\nfunc Later() { Alph }\n")
	labels := completion(alpha)
	c.Assert(labels, qt.Contains, "AlphaOther")
	c.Assert(labels, qt.Not(qt.Contains), "AlphaFresh")

	// Closing the document discards Alpha's buffer: its agent sees the saved
	// file again.
	notifyDocument(alpha, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	expectMarker("alpha agent after close", a, "Disk")

	// An external save reaches the saved-file agent and the closed editor
	// of its worktree, but not the sibling worktree or Beta's buffer.
	writeEditorSource(t, f.root, "Save")
	expectMarker("saved-file agent after save", disk, "Save")
	expectMarker("alpha agent after save", a, "Save")
	expectMarker("sibling saved-file agent after save", siblingDisk, "Disk")
	change(beta, uri, 3, editorSource("Beta"))
	expectMarker("beta agent after recovery", b, "Beta")
	definition("beta after recovery", beta, uri)

	// The sibling worktree bound packages that another session checked.
	stats := engine.ReadStats()
	c.Assert(stats.SharedBinds > before.SharedBinds, qt.IsTrue, qt.Commentf("%+v", stats))
	c.Assert(nativeText(t, ctx, siblingDisk, "go_search", map[string]any{"query": "Signal"}), qt.Contains, "BeforeSignal")
}
