package project

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestWorktreeNotes(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	r, directory := registryFixture(t)
	notes, err := r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.HasLen, 0)

	first, err := r.Add(ctx, Config{Root: t.TempDir()})
	c.Assert(err, qt.IsNil)
	second, err := r.Add(ctx, Config{Root: t.TempDir()})
	c.Assert(err, qt.IsNil)
	one, two := Worktree{Root: "/one", GitDirectory: "/repo/.git/worktrees/one"}, Worktree{Root: "/two", GitDirectory: "/repo/.git/worktrees/two"}
	c.Assert(r.NoteWorktree(ctx, first.ID, one), qt.IsNil)
	c.Assert(r.NoteWorktree(ctx, second.ID, two), qt.IsNil)
	again, err := Open(directory)
	c.Assert(err, qt.IsNil)
	notes, err = again.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.DeepEquals, map[string]Worktree{first.ID: one, second.ID: two})

	// A new note drops those about removed registrations.
	_, err = r.Remove(ctx, first.ID, first.Revision)
	c.Assert(err, qt.IsNil)
	c.Assert(failureCode(t, r.NoteWorktree(ctx, first.ID, one)), qt.Equals, contract.CodeUnknownContext)
	c.Assert(r.NoteWorktree(ctx, second.ID, one), qt.IsNil)
	notes, err = r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.DeepEquals, map[string]Worktree{second.ID: one})

	// The registrations do not depend on the notes.
	path := filepath.Join(directory, "worktrees.json")
	for _, content := range []string{"", "{", `{"version":2,"worktrees":{"p":{}}}`, `{"version":1}`} {
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
		notes, err = r.Worktrees(ctx)
		c.Assert(err, qt.IsNil)
		c.Assert(notes, qt.HasLen, 0)
		c.Assert(r.NoteWorktree(ctx, second.ID, two), qt.IsNil)
		notes, err = r.Worktrees(ctx)
		c.Assert(err, qt.IsNil)
		c.Assert(notes, qt.DeepEquals, map[string]Worktree{second.ID: two})
	}
	entries, err := os.ReadDir(directory)
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 3) // registry.json, registry.lock, worktrees.json
}
