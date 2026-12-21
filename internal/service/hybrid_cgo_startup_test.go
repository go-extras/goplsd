//go:build darwin || linux

package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestEngineHybridCgoPreparesKeeperAtStartup(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), cgoTestTimeout(2*time.Minute))
	defer cancel()
	f := newEditorFixtureWith(t, ctx, cgoTestLimits(0), editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	const source = "package fixture\n\n// #define N 7\nimport \"C\"\n\nvar Size [C.N]byte\nvar Copy = Size\n"
	path := filepath.Join(f.root, "api.go")
	c.Assert(os.WriteFile(path, []byte(source), 0o600), qt.IsNil)
	// On macOS, the request may spell the temporary directory as /var.
	// Navigation returns the physical URI.
	physical, err := filepath.EvalSymlinks(path)
	c.Assert(err, qt.IsNil)
	hybrid, closeHybrid := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Hybrid: true})
	defer closeHybrid()
	// Check before even asking for the catalog. A call must not pay
	// for the original startup or retain the initialization lease.
	contexts := f.s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	keeper := contexts[0]
	c.Assert(keeper.Indexed, qt.IsFalse)
	c.Assert(keeper.Clients, qt.Equals, 0)
	_, err = hybrid.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	for range 2 {
		result, err := hybrid.CallTool(ctx, &mcp.CallToolParams{Name: hybridDefinition, Arguments: map[string]any{
			"uri": watch.PathURI(path), "byteOffset": strings.LastIndex(source, "Size"),
		}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse)
		nav := navigationPayload(t, result)
		c.Assert(nav.Engine, qt.Equals, "goplsd-engine")
		c.Assert(nav.Locations, qt.HasLen, 1)
		c.Assert(nav.Locations[0].URI, qt.Equals, watch.PathURI(physical))
		c.Assert(nav.Locations[0].Range.Start, qt.Equals, indexPoint{Line: 5, Character: 4})
		waitNoHybridLease(t, ctx, f.s, keeper.ContextID)
		contexts = f.s.manager.Status().Contexts
		c.Assert(contexts, qt.HasLen, 1)
		c.Assert(contexts[0].ContextID, qt.Equals, keeper.ContextID)
	}
}
