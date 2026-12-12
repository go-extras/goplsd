package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

func factorySpec(t *testing.T, root string) manager.Spec {
	t.Helper()
	goExecutable, err := resolveExecutable("go")
	qt.New(t).Assert(err, qt.IsNil)
	return manager.Spec{ContextID: "embedded", Root: root, ModuleRoots: []string{root}, Environment: os.Environ(), GoExecutable: goExecutable}
}

func searchText(t *testing.T, ctx context.Context, client manager.Client, query string) string {
	t.Helper()
	c := qt.New(t)
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": query}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	var text strings.Builder
	for _, content := range result.Content {
		if content, ok := content.(*mcp.TextContent); ok {
			text.WriteString(content.Text)
		}
	}
	return text.String()
}

// A manager session opened by the factory loads the workspace, serves the
// native MCP tools, follows file changes and moves to a new generation,
// all in this process.
func TestFactorySessionServesNativeMCPInProcess(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOPLSCACHE", fileCache(t))
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root := writeWorktree(t, uniqueModule(sharedModule))
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 7)
	c.Assert(err, qt.IsNil)

	opened, err := factory.Open(ctx, factorySpec(t, root), 1, nil)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	c.Assert(opened.Identity(), qt.Equals, contract.Identity{ContextID: "embedded", Generation: 1, BackendEpoch: 7})
	c.Assert(opened.Barrier(ctx), qt.IsNil)

	client, err := opened.Connect(ctx)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(client.Close(), qt.IsNil) }()
	c.Assert(client.InitializeResult().ServerInfo.Name, qt.Equals, "gopls")
	tools, err := client.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	c.Assert(names, qt.Contains, "go_search")
	c.Assert(searchText(t, ctx, client, "Answer"), qt.Contains, "api.go")

	// Status reports the work counters of the process.
	status, ok := factory.Status().(map[string]any)
	c.Assert(ok, qt.IsTrue)
	work, ok := status["work"].(Stats)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%#v", status))
	c.Assert(work.Loads > 0 && work.Parses > 0 && work.SyntaxChecks > 0, qt.IsTrue, qt.Commentf("%+v", work))

	// A saved change reaches the session through NotifyChanges.
	path := filepath.Join(root, "api", "added.go")
	c.Assert(os.WriteFile(path, []byte("package api\n\nfunc AddedLater() {}\n"), 0o600), qt.IsNil)
	c.Assert(opened.NotifyChanges(ctx, []watch.Event{{URI: keeper.FileURI(path), Type: 1}}), qt.IsNil)
	reconciler, ok := opened.(manager.SnapshotReconciler)
	c.Assert(ok, qt.IsTrue)
	c.Assert(reconciler.ReconcileSnapshot(ctx, 2, watch.Snapshot{}, watch.Snapshot{}, nil, func(context.Context) error { return nil }), qt.IsNil)
	c.Assert(opened.Identity().Generation, qt.Equals, uint64(2))
	c.Assert(searchText(t, ctx, client, "AddedLater"), qt.Contains, "added.go")
}

// The engine runs the process's go command, so it refuses a profile that
// selects another one instead of silently using a different SDK.
func TestFactoryRefusesAnotherGoExecutable(t *testing.T) {
	c := qt.New(t)
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	other := filepath.Join(t.TempDir(), "go")
	c.Assert(os.WriteFile(other, []byte("#!/bin/sh\n"), 0o700), qt.IsNil) // #nosec G306 -- the fake go command must be executable.
	spec := factorySpec(t, t.TempDir())
	spec.GoExecutable = other
	_, err = factory.Open(t.Context(), spec, 1, nil)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}
