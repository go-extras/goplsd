package gocommandguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestChecksumOverlayPreservesExactContentAndMissingState(t *testing.T) {
	t.Parallel()
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "present"}[exists], func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			parent, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			work := filepath.Join(parent, "go.work")
			var content []byte
			if exists {
				content = []byte("example.test/dependency v1.0.0 h1:fixture\n")
				c.Assert(os.WriteFile(work+".sum", content, 0o600), qt.IsNil)
			}
			overlay, cleanup, err := WorkspaceChecksumOverlay(t.Context(), "", []string{"GOWORK=" + work})
			c.Assert(err, qt.IsNil)
			t.Cleanup(func() { c.Check(cleanup(), qt.IsNil) })
			// #nosec G304 -- Both paths belong to this operation's owned overlay fixture.
			data, err := os.ReadFile(overlay)
			c.Assert(err, qt.IsNil)
			var decoded struct{ Replace map[string]string }
			c.Assert(json.Unmarshal(data, &decoded), qt.IsNil)
			// #nosec G304 -- Read the generated private copy selected by our own overlay.
			copied, err := os.ReadFile(decoded.Replace[work+".sum"])
			c.Assert(err, qt.IsNil)
			c.Assert(string(copied), qt.Equals, string(content))
			if !exists {
				_, err := os.Stat(work + ".sum")
				c.Assert(err, qt.ErrorIs, os.ErrNotExist)
			}
		})
	}
}

func TestChecksumGuardRefusesSpecialAndOversizedFilesButIgnoresInactiveWorkspaces(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	work := filepath.Join(t.TempDir(), "go.work")
	c.Assert(os.Mkdir(work+".sum", 0o700), qt.IsNil)
	_, _, err := WorkspaceChecksumOverlay(t.Context(), "", []string{"GOWORK=" + work})
	c.Assert(err, qt.ErrorIs, safefs.ErrNotRegular)
	overlay, cleanup, err := WorkspaceChecksumOverlay(t.Context(), "", []string{"GOWORK=" + work, "GOWORK=off"})
	c.Assert(err, qt.IsNil)
	c.Assert(overlay, qt.Equals, "")
	c.Assert(cleanup(), qt.IsNil)
	c.Assert(os.Remove(work+".sum"), qt.IsNil)
	// #nosec G304 -- The test creates a bounded sparse file in its own temporary directory.
	file, err := os.OpenFile(work+".sum", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	c.Assert(err, qt.IsNil)
	c.Assert(file.Truncate(ChecksumLimit+1), qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	_, _, err = WorkspaceChecksumOverlay(t.Context(), "", []string{"GOWORK=" + work})
	c.Assert(err, qt.ErrorIs, safefs.ErrTooLarge)
}
