package service

import (
	"context"
	"encoding/json"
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

// The strict and resilient sessions see the same offline checksum refusal.
// Only the test can repair the files. A caller that fixes them can use the
// very same stdio connection, including clients that cache their tool catalog.
func TestEngineMCPRecoversMissingWorkspaceChecksum(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	app := filepath.Join(root, "app")
	cache := t.TempDir()
	work := filepath.Join(root, "go.work")
	c.Assert(os.Mkdir(app, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(work, []byte("go 1.26.11\n\nuse ./app\n"), 0o600), qt.IsNil)
	// A local replacement requires resolution of the selected module graph
	// before attachment, even if the package in the replacement is unused.
	c.Assert(os.WriteFile(filepath.Join(app, "go.mod"), []byte("module example.test/restored\n\ngo 1.26.11\n\nrequire example.test/dependency "+testmodule.Version+"\n\nreplace example.test/sibling => ../sibling\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(app, "app.go"), []byte("package app\nimport \"example.test/dependency\"\nvar Marker = dependency.Value\n"), 0o600), qt.IsNil)
	installIndexedDependency(t, ctx, app, cache)
	pinned := filepath.Join(root, "pinned")
	c.Assert(os.Rename(filepath.Join(app, "go.sum"), pinned), qt.IsNil)
	reg := f.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none",
		Profiles: map[string]project.Profile{"default": {GOWORK: work, CGO: "0", Env: map[string]string{"GOMODCACHE": cache}}}}})
	c.Assert(reg.Error, qt.IsNil)
	selection := bridge.Selection{Root: root, Multi: true}
	strict, err := connectNativeClient(t, ctx, f.runtimeDir, selection)
	if strict != nil {
		c.Check(strict.Close(), qt.IsNil)
	}
	_, statErr := os.Stat(work + ".sum")
	c.Assert(statErr, qt.ErrorIs, os.ErrNotExist)
	c.Assert(failureCode(err), qt.Equals, string(contract.CodeWorkspaceChecksumMissing), qt.Commentf("%v", err))

	selection.Resilient = true
	client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, selection)
	defer closeClient()
	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		c.Assert(err, qt.IsNil)
		c.Assert(res.IsError, qt.IsFalse, qt.Commentf("%s", contentText(res)))
		return contentText(res)
	}
	status := func(retry bool) string { return call("goplsd_workspace_status", map[string]any{"retry": retry}) }
	// The Go tool waits for the first load and then gives its reason.
	refused, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_workspace", Arguments: map[string]any{}})
	c.Assert(err, qt.IsNil)
	c.Assert(refused.IsError, qt.IsTrue)
	c.Assert(contentText(refused), qt.Contains, "go.work.sum")
	c.Assert(status(false), qt.Contains, "workspace_checksum_missing")
	c.Assert(status(true), qt.Contains, "go.work.sum")
	_, err = os.Stat(work + ".sum")
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	var choices []bridge.Choice
	c.Assert(json.Unmarshal([]byte(call("goplsd_contexts", map[string]any{})), &choices), qt.IsNil)
	var healthy string
	healthyRoot, err := project.CanonicalPath(f.root)
	c.Assert(err, qt.IsNil)
	for _, choice := range choices {
		if choice.Root == healthyRoot {
			healthy = choice.ContextID
		}
	}
	c.Assert(healthy, qt.Not(qt.Equals), "", qt.Commentf("available choices: %+v", choices))
	text := call("goplsd_dispatch", map[string]any{"contextId": healthy, "tool": "go_search", "arguments": map[string]any{"query": "DiskMarker"}})
	c.Assert(text, qt.Contains, "DiskMarker")
	c.Assert(status(false), qt.Contains, "degraded")
	c.Assert(os.Rename(pinned, work+".sum"), qt.IsNil)
	c.Assert(status(true), qt.Contains, "attached")
	c.Assert(call("go_workspace", map[string]any{}), qt.Contains, "example.test/restored")
}

// Loading the same workspace twice must not require new checksums just
// because another project has cached an unused dependency's go.mod.
func TestEngineMCPWorkspaceSurvivesCacheGrowth(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	cache := t.TempDir()
	work := filepath.Join(root, "go.work")
	files := map[string]string{
		"go.work":    "go 1.26.11\n\nuse ./app\n",
		"app/go.mod": "module example.test/app\n\ngo 1.26.11\n\nrequire example.test/lib v1.0.0\nreplace example.test/lib => ../lib\n",
		"app/app.go": "package app\nimport _ \"example.test/lib\"\n",
		"lib/go.mod": "module example.test/lib\n\ngo 1.26.11\n\nrequire example.test/dependency v1.0.0\n",
		"lib/lib.go": "package lib\n",
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	proxy := testmodule.Proxy(t, "example.test/dependency", nil)
	open := func(dir string) *os.Root {
		t.Helper()
		base, err := os.OpenRoot(dir)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(base.Close(), qt.IsNil) })
		return base
	}
	source, dest, checkout := open(proxy), open(cache), open(root)
	cacheMetadata := func(suffix string) {
		t.Helper()
		name := filepath.Join("example.test", "dependency", "@v", testmodule.Version+suffix)
		data, readErr := source.ReadFile(name)
		c.Assert(readErr, qt.IsNil)
		path := filepath.Join("cache", "download", name)
		c.Assert(dest.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(dest.WriteFile(path, data, 0o600), qt.IsNil)
	}
	cacheMetadata(".info")
	reply := f.s.Control(ctx, Request{Version: ProtocolVersion, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none",
		Profiles: map[string]project.Profile{"default": {GOWORK: work, CGO: "0", Env: map[string]string{"GOMODCACHE": cache}}}}})
	c.Assert(reply.Error, qt.IsNil)
	check := func() {
		t.Helper()
		client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: root, Multi: true})
		defer closeClient()
		res, callErr := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_workspace", Arguments: map[string]any{}})
		c.Assert(callErr, qt.IsNil)
		c.Assert(res.IsError, qt.IsFalse, qt.Commentf("%s", contentText(res)))
		c.Assert(contentText(res), qt.Contains, "example.test/app")
		for name, content := range files {
			data, readErr := checkout.ReadFile(name)
			c.Assert(readErr, qt.IsNil)
			c.Assert(string(data), qt.Equals, content)
		}
		for _, name := range []string{"go.work.sum", "app/go.sum", "lib/go.sum"} {
			_, statErr := checkout.Stat(name)
			c.Assert(statErr, qt.ErrorIs, os.ErrNotExist)
		}
	}
	check()
	cacheMetadata(".mod")
	check()
}
