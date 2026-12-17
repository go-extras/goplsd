package service

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
)

// An editor sends notifications back to back: they have no reply to wait
// for. A burst of more frames than the pending limit, which used to bound
// the queue, must reach the engine complete and in order, and the editor
// keeps its session (#443). The scripted editor sets verboseWorkDoneProgress,
// as the WaveHouse driver did, so the engine also waits inside every
// didChange for the editor to answer window/workDoneProgress/create. The
// burst fits the queue budget; TestEditorCallbackInsideANotification covers
// a reader that waits for queue space.
func TestEngineEditorKeepsANotificationBurst(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true})
	client, opened, abort := openEditor(t, ctx, f, "burst editor", "Burst")
	defer abort()
	uri := keeper.FileURI(filepath.Join(f.root, "api.go"))
	last := 1 + 3*limits.MaxPending
	var sent uint64
	for version := 2; version <= last; version++ {
		c.Assert(client.Notify(ctx, "textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": version},
			"contentChanges": []map[string]string{{"text": editorSource(fmt.Sprintf("Burst%d", version))}},
		}), qt.IsNil)
		sent++
	}
	// The request follows the burst, so its answer reflects the last change.
	marker := fmt.Sprintf("Burst%dMarker", last)
	var symbols json.RawMessage
	c.Assert(client.Call(ctx, "workspace/symbol", map[string]any{"query": marker}, &symbols), qt.IsNil)
	c.Assert(string(symbols), qt.Contains, marker)
	info := waitEditor(t, ctx, f.s, "burst editor")
	c.Assert(info.Handle, qt.Equals, opened.Handle)
	c.Assert(info.DocumentSequence, qt.Equals, opened.DocumentSequence+sent)
}
