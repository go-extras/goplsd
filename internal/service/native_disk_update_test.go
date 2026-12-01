package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/manager"
)

func TestNativeKeeperRetainsVerifiedDiskEdits(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	f := newEditorFixture(t, ctx, limits)
	const initial = "package fixture\nfunc CurrentChoice() string { return FirstChoice() }\n"
	const changed = "package fixture\nfunc CurrentChoice() string { return OtherChoice() }\n"
	declaration := filepath.Join(f.root, "choices.go")
	consumer := filepath.Join(f.root, "consumer.go")
	c.Assert(os.WriteFile(declaration, []byte("package fixture\nfunc FirstChoice() string { return \"first\" }\nfunc OtherChoice() string { return \"other\" }\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(consumer, []byte(initial), 0o600), qt.IsNil)
	oldTime := time.Date(2021, 1, 2, 0, 0, 0, 0, time.UTC)
	c.Assert(os.Chtimes(consumer, oldTime, oldTime), qt.IsNil)

	editorConnection, editor, abortEditor := openEditor(t, ctx, f, "save editor", "Overlay")
	defer abortEditor()
	overlay, closeOverlay := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: editor.Handle})
	defer closeOverlay()
	first, closeFirst := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeFirst()
	second, closeSecond := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSecond()
	verifyReference := func(peer *mcp.ClientSession, symbol string, expectConsumer bool) manager.Metadata {
		t.Helper()
		result, err := peer.CallTool(ctx, &mcp.CallToolParams{
			Name: "go_symbol_references", Arguments: map[string]any{"file": declaration, "symbol": symbol},
		})
		c.Assert(err, qt.IsNil)
		c.Assert(result, qt.IsNotNil)
		c.Assert(result.IsError, qt.IsFalse)
		want := "The object has 1 references."
		if expectConsumer {
			want = "The object has 2 references."
		}
		c.Assert(strings.HasPrefix(contentText(result), want), qt.IsTrue)
		c.Assert(strings.Contains(filepath.ToSlash(contentText(result)), "/consumer.go\n"), qt.Equals, expectConsumer)
		raw, err := json.Marshal(result.GetMeta()[bridge.MetadataKey])
		c.Assert(err, qt.IsNil)
		var metadata manager.Metadata
		c.Assert(json.Unmarshal(raw, &metadata), qt.IsNil)
		c.Assert(metadata.Fresh, qt.IsTrue)
		c.Assert(metadata.Identity.Generation > 0, qt.IsTrue)
		return metadata
	}
	last := verifyReference(first, "FirstChoice", true)
	secondBefore := verifyReference(second, "OtherChoice", false)
	c.Assert(secondBefore.Identity, qt.Equals, last.Identity)
	edits := 8
	if runtime.GOOS == "darwin" {
		edits += 4
	}
	for i := range edits {
		prior, err := os.Stat(consumer)
		c.Assert(err, qt.IsNil)
		body := changed
		swapped := i%2 == 0
		if !swapped {
			body = initial
		}
		preserve := i%4 < 2
		atomicSave := i >= 8
		if atomicSave {
			temp := filepath.Join(f.root, ".atomic-save")
			c.Assert(os.WriteFile(temp, []byte(body), 0o600), qt.IsNil)
			c.Assert(os.Rename(temp, consumer), qt.IsNil)
		} else {
			c.Assert(os.WriteFile(consumer, []byte(body), 0o600), qt.IsNil)
		}
		if preserve {
			c.Assert(os.Chtimes(consumer, prior.ModTime(), prior.ModTime()), qt.IsNil)
		}
		metadata := verifyReference(first, "FirstChoice", !swapped)
		info, err := os.Stat(consumer)
		c.Assert(err, qt.IsNil)
		c.Assert(os.SameFile(prior, info), qt.Equals, !atomicSave)
		c.Assert(info.Size(), qt.Equals, prior.Size())
		c.Assert(info.ModTime().Equal(prior.ModTime()), qt.Equals, preserve)
		secondAfter := verifyReference(second, "OtherChoice", swapped)
		c.Assert(secondAfter.Identity, qt.Equals, metadata.Identity)
		c.Assert(secondAfter.Sequence, qt.Equals, metadata.Sequence)
		c.Assert(metadata.Sequence > last.Sequence, qt.IsTrue)
		c.Assert(metadata.Revision, qt.Not(qt.Equals), last.Revision)
		c.Assert(metadata.Identity.BackendEpoch, qt.Equals, last.Identity.BackendEpoch)
		c.Assert(metadata.Identity.Generation, qt.Equals, last.Identity.Generation)
		last = metadata
		editorResult := nativeText(t, ctx, overlay, "go_search", map[string]any{"query": "Marker"})
		c.Assert(editorResult, qt.Contains, "OverlayMarker")
		c.Assert(editorResult, qt.Not(qt.Contains), "DiskMarker")
		states := f.pool.Status()
		c.Assert(states, qt.HasLen, 1)
		c.Assert(states[0].Sessions, qt.Equals, 2)
	}
	var rejected json.RawMessage
	c.Assert(editorConnection.Call(ctx, "goplsd/diskUpdateV1", map[string]any{"changes": []any{}}, &rejected), qt.IsNotNil)

	// Still in the qualified build profile, so the declaration remains
	// visible. The new build constraint requires normal reconstruction.
	withTag := "//go:build " + runtime.GOOS + "\n\n" + initial
	c.Assert(os.WriteFile(consumer, []byte(withTag), 0o600), qt.IsNil)
	afterTag := verifyReference(first, "FirstChoice", true)
	c.Assert(afterTag.Identity.Generation, qt.Not(qt.Equals), last.Identity.Generation)
	c.Assert(afterTag.Identity.BackendEpoch, qt.Equals, last.Identity.BackendEpoch)
	last = afterTag

	// A new source file changes the inventory topology and restores the
	// ordinary reconstruction behavior.
	added := filepath.Join(f.root, "added.go")
	c.Assert(os.WriteFile(added, []byte("package fixture\nfunc AddedTopologyMarker() {}\n"), 0o600), qt.IsNil)
	result, err := first.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "AddedTopologyMarker"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	c.Assert(contentText(result), qt.Contains, "AddedTopologyMarker")
	data, err := json.Marshal(result.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var metadata manager.Metadata
	c.Assert(json.Unmarshal(data, &metadata), qt.IsNil)
	c.Assert(metadata.Identity.Generation, qt.Not(qt.Equals), last.Identity.Generation)
	c.Assert(metadata.Identity.BackendEpoch, qt.Equals, last.Identity.BackendEpoch)
}
