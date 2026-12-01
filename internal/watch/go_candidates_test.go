package watch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestGoCandidateObservationTracksPresenceWithoutReadingSource(t *testing.T) {
	c := qt.New(t)
	base := t.TempDir()
	candidate := filepath.Join(base, "nested", "candidate")
	options, err := Pin(Options{GoCandidates: []string{candidate}, MaxFiles: 1, MaxBytes: 1, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	scan := func() Snapshot {
		t.Helper()
		snapshot, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil)
		c.Assert(snapshot.Bytes, qt.Equals, int64(0))
		c.Assert(snapshot.Entries, qt.HasLen, 0)
		return snapshot
	}
	missing := scan()
	c.Assert(os.MkdirAll(filepath.Join(candidate, "directory.go"), 0o700), qt.IsNil)
	write(t, filepath.Join(candidate, "notes.txt"), "not a Go source")
	c.Assert(scan().Revision, qt.Equals, missing.Revision)
	source := filepath.Join(candidate, "_ignored.go")
	write(t, source, "//go:build ignore\n\npackage candidate\n")
	selected := scan()
	c.Assert(selected.Revision, qt.Not(qt.Equals), missing.Revision)
	write(t, source, "package candidate\nvar Exported = 1\n")
	c.Assert(scan().Revision, qt.Equals, selected.Revision)
	c.Assert(os.Remove(source), qt.IsNil)
	c.Assert(scan().Revision, qt.Equals, missing.Revision)
}

func TestCandidateDirectoryReadHonorsCancellation(t *testing.T) {
	c := qt.New(t)
	path := t.TempDir()
	write(t, filepath.Join(path, "candidate.go"), "package candidate\n")
	root, err := os.OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	found, err := hasGoSource(ctx, root, ".", nil)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(found, qt.IsFalse)
}
