package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/manager"
)

// Issue #395: a keeper that loaded a package while its go:embed pattern
// matched nothing keeps the "no matching files found" error after the file
// returns, because gopls reloads package metadata only for Go and module
// files. Native diagnostics must come from a keeper that has seen the file
// appear and disappear. A file that no pattern selects keeps the keeper.
func TestEngineNativeDiagnosticsFollowEmbeddedFiles(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true})
	source := filepath.Join(f.root, "warpc", "warpc.go")
	asset := filepath.Join(f.root, "warpc", "wasm", "webp.wasm")
	c.Assert(os.MkdirAll(filepath.Dir(asset), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(source, []byte("package warpc\n\nimport _ \"embed\"\n\n//go:embed wasm/webp.wasm\nvar webp []byte\n\n// Size uses the embedded module.\nfunc Size() int { return len(webp) }\n"), 0o600), qt.IsNil)

	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	const missing = "no matching files found"
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(), qt.Contains, missing)
	before := openedSessions(t, f)

	c.Assert(os.WriteFile(filepath.Join(filepath.Dir(asset), "notes.txt"), []byte("not embedded\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, missing)
	c.Assert(openedSessions(t, f), qt.Equals, before, qt.Commentf("an unselected file replaced the keeper"))

	c.Assert(os.WriteFile(asset, []byte("\x00asm\x01\x00\x00\x00"), 0o600), qt.IsNil)
	text := diagnostics()
	c.Assert(text, qt.Not(qt.Contains), missing, qt.Commentf("%s", text))

	c.Assert(os.Remove(asset), qt.IsNil)
	c.Assert(diagnostics(), qt.Contains, missing)
}

// openedSessions counts the engine sessions that the service has opened.
func openedSessions(t *testing.T, f *editorFixture) int64 {
	t.Helper()
	c := qt.New(t)
	status, ok := f.s.backendStatus().(map[string]any)
	c.Assert(ok, qt.IsTrue)
	sessions, ok := status["sessions"].(map[string]int64)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%#v", status))
	return sessions["opened"]
}
