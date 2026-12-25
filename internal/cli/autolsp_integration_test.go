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
	"github.com/go-extras/goplsd/internal/testdir"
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
	testdir.UseHome(t, home)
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
	client := startLSP(t, ctx, runtimeDir, main)
	// No other checkout may report anything while the client waits.
	diagnosed := func(path, text string) {
		t.Helper()
		client.diagnosed(t, path, text, func(reported string) bool { return watch.Within(main, reported) })
	}
	edit := func(path, text string) {
		t.Helper()
		client.edit(t, path, text)
	}
	edit(filepath.Join(main, "lib", "lib.go"), library)
	edit(filepath.Join(linked, "lib", "lib.go"), "package lib\n\nfunc Name() int { return 1 }\n")
	diagnosed(filepath.Join(linked, "caller.go"), "cannot use lib.Name()")
	// The client must not enroll another repository by editing a file there.
	edit(filepath.Join(foreign, "foreign.go"), "package foreign\n\nvar broken int = \"\"\n")
	diagnosed(filepath.Join(foreign, "foreign.go"), "goplsd project add")
	client.close(t)
}

// languageClient talks to a launcher as an agent does.
type languageClient struct {
	in     io.WriteCloser
	input  io.Closer
	reader *bufio.Reader
	stderr *strings.Builder
	done   chan int
}

func startLSP(t *testing.T, ctx context.Context, runtimeDir, root string) *languageClient {
	t.Helper()
	input, in := io.Pipe()
	output, out := io.Pipe()
	l := &languageClient{in: in, input: input, reader: bufio.NewReader(output), stderr: &strings.Builder{}, done: make(chan int, 1)}
	go func() {
		code := runNativeCLI(ctx, []string{"lsp", "--auto-project", "--runtime-dir", runtimeDir}, input, out, l.stderr, version.Info{})
		if err := out.Close(); err != nil {
			code = 1
		}
		l.done <- code
	}()
	l.send(t, "initialize", 1, map[string]any{"processId": nil, "rootUri": watch.PathURI(root), "capabilities": map[string]any{}})
	l.send(t, "initialized", 0, map[string]any{})
	return l
}

func (l *languageClient) send(t *testing.T, method string, id int, params any) {
	t.Helper()
	c := qt.New(t)
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id > 0 {
		message["id"] = id
	}
	data, err := json.Marshal(message)
	c.Assert(err, qt.IsNil)
	_, err = fmt.Fprintf(l.in, "Content-Length: %d\r\n\r\n%s", len(data), data)
	c.Assert(err, qt.IsNil)
}

func (l *languageClient) edit(t *testing.T, path, text string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	document := map[string]any{"uri": watch.PathURI(path), "languageId": "go", "version": 1, "text": text}
	l.send(t, "textDocument/didOpen", 0, map[string]any{"textDocument": document})
	l.send(t, "textDocument/didSave", 0, map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(path)}})
}

// diagnosed waits for a message about a file.
func (l *languageClient) diagnosed(t *testing.T, path, text string, unwanted func(reported string) bool) {
	t.Helper()
	c := qt.New(t)
	for {
		raw, err := lspwire.Read(l.reader)
		c.Assert(err, qt.IsNil, qt.Commentf("waiting for %q", text))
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
		for _, item := range message.Params.Diagnostics {
			c.Assert(unwanted(reported), qt.IsFalse, qt.Commentf("%s", raw))
			c.Assert(item.Message, qt.Not(qt.Contains), "restarting or stopped")
			if reported == path && strings.Contains(item.Message, text) {
				return
			}
		}
	}
}

func (l *languageClient) close(t *testing.T) {
	t.Helper()
	c := qt.New(t)
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, l.reader)
		drained <- err
	}()
	l.send(t, "shutdown", 2, nil)
	l.send(t, "exit", 0, nil)
	c.Assert(l.in.Close(), qt.IsNil) // a child process ends only when its input is closed
	select {
	case code := <-l.done:
		c.Assert(code, qt.Equals, 0, qt.Commentf("%s", l.stderr.String()))
	case <-time.After(15 * time.Second):
		t.Fatal("the language server did not exit")
	}
	c.Assert(<-drained, qt.IsNil)
	c.Assert(l.input.Close(), qt.IsNil)
}
