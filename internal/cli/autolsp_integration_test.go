package cli_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/version"
	"github.com/go-extras/goplsd/internal/watch"
)

// An agent starts one language server in the main checkout and edits files in
// a worktree. It must see what the edit breaks there, and nothing about the
// main checkout.
func exerciseAutomaticLSP(t *testing.T, ctx context.Context, runtimeDir string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("needs git")
	}
	c := qt.New(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	t.Setenv("HOME", home)
	main, linked, foreign := filepath.Join(home, "main"), filepath.Join(home, "linked"), filepath.Join(home, "foreign")
	run := func(dir string, args ...string) {
		t.Helper()
		// #nosec G204 -- Runs the installed Git on a repository of this test.
		command := exec.CommandContext(ctx, git, append([]string{"-C", dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GIT_") {
				command.Env = append(command.Env, entry)
			}
		}
		command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		output, err := command.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("git %v: %s", args, output))
	}
	library := "package lib\n\nfunc Name() string { return \"x\" }\n"
	for name, text := range map[string]string{
		filepath.Join(main, "go.mod"):        "module example.test/editor\n\ngo 1.26.11\n",
		filepath.Join(main, "caller.go"):     "package editor\n\nimport \"example.test/editor/lib\"\n\nfunc Caller() string { return lib.Name() }\n",
		filepath.Join(main, "lib", "lib.go"): library,
		filepath.Join(foreign, "go.mod"):     "module example.test/foreign\n\ngo 1.26.11\n",
		filepath.Join(foreign, "foreign.go"): "package foreign\n",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(name), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(name, []byte(text), 0o600), qt.IsNil)
	}
	for _, dir := range []string{main, foreign} {
		run(dir, "init", "-q")
		run(dir, "add", ".")
		run(dir, "commit", "-q", "-m", "fixture")
	}
	run(main, "worktree", "add", "-q", linked)

	t.Chdir(main)
	input, in := io.Pipe()
	output, out := io.Pipe()
	done := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		code := runNativeCLI(ctx, []string{"lsp", "--auto-project", "--runtime-dir", runtimeDir}, input, out, &stderr, version.Info{})
		if err := out.Close(); err != nil {
			code = 1
		}
		done <- code
	}()
	send := func(method string, id int, params any) {
		t.Helper()
		message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id > 0 {
			message["id"] = id
		}
		data, err := json.Marshal(message)
		c.Assert(err, qt.IsNil)
		_, err = fmt.Fprintf(in, "Content-Length: %d\r\n\r\n%s", len(data), data)
		c.Assert(err, qt.IsNil)
	}
	reader := bufio.NewReader(output)
	// diagnosed waits for a message about a file. No other checkout may
	// report anything until then.
	diagnosed := func(path, text string) {
		t.Helper()
		for {
			raw, err := lspwire.Read(reader)
			c.Assert(err, qt.IsNil, qt.Commentf("%s", stderr.String()))
			var message struct {
				Method string `json:"method"`
				Params struct {
					URI         string `json:"uri"`
					Diagnostics []struct {
						Message string `json:"message"`
					} `json:"diagnostics"`
				} `json:"params"`
			}
			c.Assert(json.Unmarshal(raw, &message), qt.IsNil)
			if message.Method != "textDocument/publishDiagnostics" {
				continue
			}
			reported, err := watch.URIPath(message.Params.URI)
			c.Assert(err, qt.IsNil)
			c.Assert(watch.Within(main, reported) && len(message.Params.Diagnostics) > 0, qt.IsFalse, qt.Commentf("%s", raw))
			for _, item := range message.Params.Diagnostics {
				if reported == path && strings.Contains(item.Message, text) {
					return
				}
			}
		}
	}
	edit := func(path, text string) {
		t.Helper()
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
		document := map[string]any{"uri": watch.PathURI(path), "languageId": "go", "version": 1, "text": text}
		send("textDocument/didOpen", 0, map[string]any{"textDocument": document})
		send("textDocument/didSave", 0, map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(path)}})
	}
	send("initialize", 1, map[string]any{"processId": nil, "rootUri": watch.PathURI(main), "capabilities": map[string]any{}})
	send("initialized", 0, map[string]any{})
	edit(filepath.Join(main, "lib", "lib.go"), library)
	edit(filepath.Join(linked, "lib", "lib.go"), "package lib\n\nfunc Name() int { return 1 }\n")
	diagnosed(filepath.Join(linked, "caller.go"), "cannot use lib.Name()")
	// The client must not enroll another repository by editing a file there.
	edit(filepath.Join(foreign, "foreign.go"), "package foreign\n\nvar broken int = \"\"\n")
	diagnosed(filepath.Join(foreign, "foreign.go"), "goplsd project add")

	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, reader)
		drained <- err
	}()
	send("shutdown", 2, nil)
	send("exit", 0, nil)
	c.Assert(in.Close(), qt.IsNil) // a child process ends only when its input is closed
	select {
	case code := <-done:
		c.Assert(code, qt.Equals, 0, qt.Commentf("%s", stderr.String()))
	case <-time.After(15 * time.Second):
		t.Fatal("the language server did not exit")
	}
	c.Assert(<-drained, qt.IsNil)
	c.Assert(input.Close(), qt.IsNil)
}
