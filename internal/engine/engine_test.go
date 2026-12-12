package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
)

// The forked core answers LSP requests in the test process: no backend
// executable, manifest or socket is involved.
func TestEngineServesLSPInProcess(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOPLSCACHE", fileCache(t))
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOWORK", "off")
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	files := map[string]string{
		"go.mod":       "module example.com/embedded\n\ngo 1.26.11\n",
		"api/api.go":   "package api\n\n// Answer is defined here.\nfunc Answer() int { return 42 }\n",
		"use/use.go":   "package use\n\nimport \"example.com/embedded/api\"\n\nvar Value = api.Answer()\n",
		"broken/b.go":  "package broken\n\nvar _ = missingName\n",
		"use/other.go": "package use\n",
	}
	for name, text := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	server, conn := net.Pipe()
	served := make(chan error, 1)
	var log syncBuffer
	go func() { served <- New(Options{Log: &log}).ServeLSP(ctx, server) }()
	client, err := keeper.New(conn, keeper.Options{Identity: contract.Identity{ContextID: "embedded", BackendEpoch: 1}, Root: root})
	c.Assert(err, qt.IsNil)
	defer client.Abort()

	call := func(method string, params any) json.RawMessage {
		t.Helper()
		var result json.RawMessage
		c.Assert(client.Call(ctx, method, params, &result), qt.IsNil, qt.Commentf("%s", method))
		return result
	}
	call("initialize", map[string]any{
		"processId": os.Getpid(), "rootUri": keeper.FileURI(root),
		"workspaceFolders": []map[string]string{{"uri": keeper.FileURI(root), "name": "embedded"}},
		"capabilities":     map[string]any{},
	})
	c.Assert(client.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)

	// workspace/symbol waits for the initial load.
	c.Assert(string(call("workspace/symbol", map[string]any{"query": "Answer"})), qt.Contains, keeper.FileURI(filepath.Join(root, "api", "api.go")))

	use := keeper.FileURI(filepath.Join(root, "use", "use.go"))
	var locations []struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct{ Line, Character int } `json:"start"`
		} `json:"range"`
	}
	// Line 4 is "var Value = api.Answer()".
	position := map[string]any{"line": 4, "character": len("var Value = api.")}
	c.Assert(json.Unmarshal(call("textDocument/definition", map[string]any{"textDocument": map[string]string{"uri": use}, "position": position}), &locations), qt.IsNil)
	c.Assert(locations, qt.HasLen, 1)
	c.Assert(locations[0].URI, qt.Equals, keeper.FileURI(filepath.Join(root, "api", "api.go")))
	c.Assert(locations[0].Range.Start.Line, qt.Equals, 3)

	// Pull diagnostics report the broken package without a prior valid load.
	c.Assert(string(call("textDocument/diagnostic", map[string]any{"textDocument": map[string]string{"uri": keeper.FileURI(filepath.Join(root, "broken", "b.go"))}})), qt.Contains, "missingName")

	c.Assert(string(call("shutdown", nil)), qt.Equals, "null")
	c.Assert(client.Notify(ctx, "exit", nil), qt.IsNil)
	select {
	case err := <-served:
		c.Assert(err == nil || ctx.Err() == nil, qt.IsTrue, qt.Commentf("%v", err))
	case <-ctx.Done():
		t.Fatal("the engine did not end the session")
	}
	// The core's log went to the engine's writer, not to standard error.
	c.Assert(log.String(), qt.Contains, "go/packages.Load")
}

type syncBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

// fileCache returns a private GOPLSCACHE directory. The core finishes cache
// writes in the background after a session ends, so removal is retried.
func fileCache(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "goplsd-engine-cache-")
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(func() {
		deadline := time.Now().Add(10 * time.Second)
		for {
			err := os.RemoveAll(dir)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("remove the engine cache: %v", err)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	return dir
}
