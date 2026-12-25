package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/manager"
)

// A log that grows in the checkout neither delays an answer nor costs another
// load. Package net uses cgo on Linux if there is a C compiler, so this also
// covers a session that has run the compiler.
func TestEngineAnswersWhileALogGrows(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true})
	source := filepath.Join(f.root, "server", "server.go")
	c.Assert(os.MkdirAll(filepath.Dir(source), 0o700), qt.IsNil)
	write := func(body string) {
		t.Helper()
		c.Assert(os.WriteFile(source, []byte("package server\n\nimport \"net\"\n\nfunc Listen() (net.Listener, error) { return "+body+" }\n"), 0o600), qt.IsNil)
	}
	write(`net.Listen("tcp", ":0")`)
	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	diagnostics := func() string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{source}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	diagnostics()
	before := openedSessions(t, f)

	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for line := 0; ; line++ {
			select {
			case <-stop:
				stopped <- nil
				return
			case <-time.After(time.Millisecond):
			}
			if err := os.WriteFile(filepath.Join(f.root, "server.log"), []byte(strconv.Itoa(line)+"\n"), 0o600); err != nil {
				stopped <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		c.Check(<-stopped, qt.IsNil)
	}()
	for range 3 {
		diagnostics()
	}
	write(`net.Missing()`)
	c.Assert(diagnostics(), qt.Contains, "Missing")
	write(`net.Listen("tcp", ":1")`)
	c.Assert(diagnostics(), qt.Not(qt.Contains), "Missing")
	c.Assert(openedSessions(t, f), qt.Equals, before)

	// The background check sees each write. The project can answer all the same.
	for f.s.manager.Status().Contexts[0].State != "degraded" {
		c.Assert(ctx.Err(), qt.IsNil)
		time.Sleep(10 * time.Millisecond)
	}
	c.Assert(f.s.Loaded(ctx, bridge.Selection{Root: f.root}), qt.IsTrue)
}
