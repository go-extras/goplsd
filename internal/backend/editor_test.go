package backend

import (
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestEditorHandshakeDoesNotInventInitializeOrCapabilities(t *testing.T) {
	c := qt.New(t)
	release, err := LookupRelease("v0.24.0")
	c.Assert(err, qt.IsNil)
	adapter := adapterFixture(t, release, 9)
	peer := newKeeperFixture(t, adapter, "7")
	handle, err := adapter.BeginEditor(t.Context(), fixtureIdentity(9, "editor-a"), peer)
	c.Assert(err, qt.IsNil)
	c.Assert(peer.methods, qt.DeepEquals, []string{"gopls/handshake"})
	status, err := adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.LSPInitialized, qt.IsFalse)
	_, err = adapter.ConnectMCP(t.Context(), handle, nil)
	c.Assert(err, qt.IsNotNil)
	c.Assert(adapter.EditorInitialized(t.Context(), handle, peer.initialize, true), qt.IsNil)
	status, err = adapter.Status(handle)
	c.Assert(err, qt.IsNil)
	c.Assert(status.LSPInitialized, qt.IsTrue)
	c.Assert(status.MCPInitialized, qt.IsFalse)
	adapter.mu.Lock()
	state := adapter.sessions[handle.SessionID]
	state.startupDeadline = time.Now().Add(-time.Hour)
	lazy := state.lazyMCP
	adapter.mu.Unlock()
	c.Assert(lazy, qt.IsTrue)
	c.Assert(adapter.EditorInitialized(t.Context(), handle, peer.initialize, true), qt.IsNotNil)
	adapter.RetireSession(handle)
	c.Assert(adapter.Check(t.Context(), handle), qt.IsNotNil)
}
