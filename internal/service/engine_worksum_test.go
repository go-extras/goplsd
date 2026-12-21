package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testmodule"
)

func TestEnginePreservesMissingWorkspaceChecksum(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	defer func() {
		f.close(t)
		leaks, err := filepath.Glob(filepath.Join(f.runtimeDir, "load-*"))
		c.Check(err, qt.IsNil)
		c.Check(leaks, qt.HasLen, 0)
	}()
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	app := filepath.Join(root, "app")
	cache := t.TempDir()
	work := filepath.Join(root, "go.work")
	c.Assert(os.Mkdir(app, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(work, []byte("go 1.26.11\n\nuse ./app\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(app, "go.mod"), []byte("module example.test/restored\n\ngo 1.26.11\n\nrequire example.test/dependency "+testmodule.Version+"\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(app, "app.go"), []byte("package app\nimport \"example.test/dependency\"\nvar Marker = dependency.Value\n"), 0o600), qt.IsNil)
	installIndexedDependency(t, ctx, app, cache)
	checkout, err := os.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(checkout.Close(), qt.IsNil) })
	full, err := checkout.ReadFile("app/go.sum")
	c.Assert(err, qt.IsNil)
	c.Assert(checkout.Remove("app/go.sum"), qt.IsNil)
	reg := f.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none",
		Profiles: map[string]project.Profile{"default": {GOWORK: work, CGO: "0", Env: map[string]string{"GOMODCACHE": cache}}}}})
	c.Assert(reg.Error, qt.IsNil)
	selection := bridge.Selection{Root: root, Multi: true}
	_, before := os.Stat(work + ".sum")
	c.Assert(before, qt.ErrorIs, os.ErrNotExist)
	refused := func() {
		t.Helper()
		strict, err := connectNativeClient(t, ctx, f.runtimeDir, selection)
		if strict != nil {
			c.Check(strict.Close(), qt.IsNil)
		}
		c.Assert(failureCode(err), qt.Equals, string(contract.CodeWorkspaceChecksumMissing), qt.Commentf("%v", err))
	}
	refused()
	_, statErr := os.Stat(work + ".sum")
	c.Assert(statErr, qt.ErrorIs, os.ErrNotExist)

	_, partial, ok := bytes.Cut(full, []byte("\n"))
	c.Assert(ok, qt.IsTrue)
	c.Assert(string(partial), qt.Contains, "/go.mod h1:")
	c.Assert(checkout.WriteFile("go.work.sum", partial, 0o600), qt.IsNil)
	refused()
	got, err := checkout.ReadFile("go.work.sum")
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.DeepEquals, partial)

	c.Assert(checkout.WriteFile("go.work.sum", full, 0o600), qt.IsNil)
	client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, selection)
	defer closeClient()
	res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_workspace", Arguments: map[string]any{}})
	c.Assert(err, qt.IsNil)
	c.Assert(res.IsError, qt.IsFalse)
	c.Assert(contentText(res), qt.Contains, "example.test/restored")
	got, err = checkout.ReadFile("go.work.sum")
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.DeepEquals, full)
}
