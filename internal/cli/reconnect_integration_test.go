package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/testdir"
)

// A client keeps its launchers when the service is replaced. It must not notice
// more than a slow answer, and no edit may go unchecked.
func exerciseServiceRestart(t *testing.T) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	testdir.UseHome(t, home)
	root := filepath.Join(home, "module")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/restart\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte("package restart\n\nfunc RestartMarker() {}\n"), 0o600), qt.IsNil)
	t.Chdir(root)

	runtimeDir, goPath := cliRuntimeDir(t), cliGo(t)
	configDir := filepath.Join(t.TempDir(), "config")
	stop := serveCLI(t, ctx, runtimeDir, configDir, goPath)
	launch := startAutomaticCLI(t, ctx, runtimeDir, goPath)
	changed := make(chan struct{}, 8)
	client := launch.connectWith(t, ctx, &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
		changed <- struct{}{}
	}})
	search := func() error {
		answer, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "RestartMarker"}})
		if err != nil {
			return err
		}
		text, err := json.Marshal(answer.Content)
		c.Check(err, qt.IsNil)
		c.Check(answer.IsError, qt.IsFalse, qt.Commentf("%s", text))
		c.Check(string(text), qt.Contains, "api.go")
		return nil
	}
	c.Assert(search(), qt.IsNil)
	editor, library := startLSP(t, ctx, runtimeDir, root), filepath.Join(root, "api.go")
	broken := func(name string) string {
		return "package restart\n\nfunc RestartMarker() {}\n\nvar _ = " + name + "\n"
	}
	diagnosed := func(name string) {
		t.Helper()
		editor.diagnosed(t, library, name, func(string) bool { return false })
	}
	editor.edit(t, library, broken("beforeStop"))
	diagnosed("beforeStop")
	editor.edit(t, library, broken("whileStopping"))

	stop()
	waiting := make(chan error, 1)
	go func() { waiting <- search() }()
	select {
	case err := <-waiting:
		t.Fatalf("answer without a service: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	stop = serveCLI(t, ctx, runtimeDir, configDir, goPath)
	c.Assert(<-waiting, qt.IsNil)
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("the client was not told about the new service")
	}
	c.Assert(search(), qt.IsNil)
	diagnosed("whileStopping")
	stop()
	editor.edit(t, library, broken("withoutService"))
	stop = serveCLI(t, ctx, runtimeDir, configDir, goPath)
	diagnosed("withoutService")
	editor.close(t)
	stop()
	c.Assert(client.Close(), qt.IsNil)
	launch.wait(t)
}
