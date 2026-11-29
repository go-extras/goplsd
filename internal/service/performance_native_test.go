package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

func TestNativeSessionBudgetPreservesPinnedEditor(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.MaxSessionsPerShard = 2
	f := newEditorFixture(t, ctx, limits)

	editor, info, _ := openEditor(t, ctx, f, "pinned", "Overlay")
	disk, _ := nativeClient(t, ctx, f.runtimeDir, f.root)
	c.Assert(nativeText(t, ctx, disk, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "DiskMarker")
	c.Assert(f.pool.Status(), qt.HasLen, 1)
	c.Assert(f.pool.Status()[0].Sessions, qt.Equals, 2)

	other := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(other, "go.mod"), []byte("module example.com/budget\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	writeEditorSource(t, other, "Other")
	reply := f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: other, Discovery: "none"}})
	c.Assert(reply.Error, qt.IsNil)
	started := time.Now()
	binding, err := f.s.Attach(ctx, bridge.Selection{Root: other}, "over-budget")
	if binding != nil {
		t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	}
	refusal, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(refusal.Data().Code, qt.Equals, contract.CodeResourceExhausted)
	t.Logf("native capacity refusal after %s with two live sessions", time.Since(started))

	attached, _ := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: info.Handle})
	c.Assert(nativeText(t, ctx, attached, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "OverlayMarker")
	var result json.RawMessage
	c.Assert(editor.Call(ctx, "workspace/symbol", map[string]any{"query": "OverlayMarker"}, &result), qt.IsNil)
	c.Assert(string(result), qt.Contains, "OverlayMarker")
	c.Assert(f.pool.Status()[0].Epoch, qt.Equals, info.Identity.BackendEpoch)
}
