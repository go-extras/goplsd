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
	"github.com/go-extras/goplsd/internal/manager"
)

// A client can read the catalog before its project is loaded. What it reads
// then must be what the engine offers later.
func TestNativeToolsMatchTheEngine(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true, sharing: true})
	client, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	defer closeClient()
	listed, err := client.ListTools(ctx, &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	c.Assert(listed.NextCursor, qt.Equals, "")
	want, err := json.MarshalIndent(listed.Tools, "", "  ")
	c.Assert(err, qt.IsNil)
	if os.Getenv("GOPLSD_UPDATE_CATALOG") != "" {
		c.Assert(os.WriteFile(filepath.Join("..", "bridge", "native_tools.json"), append(want, '\n'), 0o600), qt.IsNil)
		return
	}
	got, err := json.MarshalIndent(bridge.NativeTools(), "", "  ")
	c.Assert(err, qt.IsNil)
	c.Assert(string(got), qt.Equals, string(want))
}
