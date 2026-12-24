package project

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestWorktreeNotes(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	r, directory := registryFixture(t)
	notes, err := r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.HasLen, 0)

	one, two := Worktree{Root: "/one", GitDirectory: "/repo/.git/worktrees/one"}, Worktree{Root: "/two", GitDirectory: "/repo/.git/worktrees/two"}
	roots := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	first, err := r.AddWorktree(ctx, Config{Root: roots[0]}, one)
	c.Assert(err, qt.IsNil)
	second, err := r.AddWorktree(ctx, Config{Root: roots[1]}, two)
	c.Assert(err, qt.IsNil)
	again, err := Open(directory)
	c.Assert(err, qt.IsNil)
	notes, err = again.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.DeepEquals, map[string]Worktree{first.ID: one, second.ID: two})

	// Only a new registration gets a note, and Add takes it away.
	manual, err := r.Add(ctx, Config{Root: roots[2]})
	c.Assert(err, qt.IsNil)
	same, err := r.AddWorktree(ctx, Config{Root: roots[2]}, one)
	c.Assert(err, qt.IsNil)
	c.Assert(same.ID, qt.Equals, manual.ID)
	_, err = r.Add(ctx, Config{Root: roots[1]})
	c.Assert(err, qt.IsNil)
	notes, err = r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.DeepEquals, map[string]Worktree{first.ID: one})

	gone := func(yes bool) func(Worktree) bool { return func(Worktree) bool { return yes } }
	for _, test := range []struct {
		id      string
		gone    bool
		removed bool
	}{{manual.ID, true, false}, {second.ID, true, false}, {first.ID, false, false}, {first.ID, true, true}, {first.ID, true, false}} {
		p, removed, err := r.RemoveWorktree(ctx, test.id, gone(test.gone))
		c.Assert(err, qt.IsNil)
		c.Assert(removed, qt.Equals, test.removed)
		if removed {
			c.Assert(p.Root, qt.Equals, roots[0])
		}
	}
	left, err := r.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(left, qt.HasLen, 2)
	notes, err = r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.HasLen, 0)

	// A changed registration belongs to the user.
	first, err = r.AddWorktree(ctx, Config{Root: roots[0]}, one)
	c.Assert(err, qt.IsNil)
	_, err = r.Update(ctx, first.ID, first.Revision, Config{Root: roots[0], Name: "mine"})
	c.Assert(err, qt.IsNil)
	_, removed, err := r.RemoveWorktree(ctx, first.ID, gone(true))
	c.Assert(err, qt.IsNil)
	c.Assert(removed, qt.IsFalse)
	notes, err = r.Worktrees(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(notes, qt.HasLen, 0)

	// The registrations do not depend on the notes. A new note drops those
	// about removed registrations.
	path := filepath.Join(directory, "worktrees.json")
	for _, content := range []string{"", "{", `{"version":2,"worktrees":{"p":{}}}`, `{"version":1}`, `{"version":1,"worktrees":{"p-old":{}}}`} {
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
		_, err = r.Worktrees(ctx)
		c.Assert(err, qt.IsNil)
		added, err := r.AddWorktree(ctx, Config{Root: t.TempDir()}, two)
		c.Assert(err, qt.IsNil)
		notes, err = r.Worktrees(ctx)
		c.Assert(err, qt.IsNil)
		c.Assert(notes, qt.DeepEquals, map[string]Worktree{added.ID: two})
	}
	entries, err := os.ReadDir(directory)
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 3) // registry.json, registry.lock, worktrees.json
}
