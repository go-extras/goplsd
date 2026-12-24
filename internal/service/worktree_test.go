package service

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
)

// Agents create and delete worktrees all day. A registration that goplsd made
// for one goes with it, and no other one does.
func TestRegistrationsOfDeletedWorktrees(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	for name, text := range map[string]string{
		"app/go.mod":     "module example.com/app\n\ngo 1.26.11\n",
		"app/a.go":       "package app\n",
		"app/sub/go.mod": "module example.com/app/sub\n\ngo 1.26.11\n",
		"plain/go.mod":   "module example.com/plain\n\ngo 1.26.11\n",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, in("app"), "init", "-q")
	gitRun(t, ctx, in("app"), "add", ".")
	gitRun(t, ctx, in("app"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	names := []string{"named", "removed", "deleted", "locked", "changed", "chosen", "module", "kept"}
	for _, name := range names {
		gitRun(t, ctx, in("app"), "worktree", "add", "-q", "--detach", in(name))
	}
	gitRun(t, ctx, in("app"), "worktree", "lock", in("locked"))

	s, _ := testService(t)
	add := func(config project.Config) {
		t.Helper()
		c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	}
	registered := func() map[string]project.Project {
		t.Helper()
		projects, err := s.registry.List(ctx)
		c.Assert(err, qt.IsNil)
		found := make(map[string]project.Project)
		for _, p := range projects {
			relative, err := filepath.Rel(base, p.ResolvedRoot)
			c.Assert(err, qt.IsNil)
			found[filepath.ToSlash(relative)] = p
		}
		return found
	}
	for _, name := range []string{"app", "plain", "removed", "deleted", "locked", "changed", "module/sub", "kept"} {
		add(project.Config{Root: in(name), Discovery: "none"})
	}
	add(project.Config{Root: in("chosen"), Discovery: "none", Name: "mine"})
	_, err = s.Choices(ctx, in("named")) // as a tool call with dir does
	c.Assert(err, qt.IsNil)
	changed := registered()["changed"]
	changed.DirectoryFilters = []string{"-sub"}
	_, err = s.registry.Update(ctx, changed.ID, changed.Revision, changed.Config)
	c.Assert(err, qt.IsNil)
	resolved, err := s.resolve(ctx, bridge.Selection{Root: in("deleted")})
	c.Assert(err, qt.IsNil)

	c.Assert(s.forgetWorktrees(ctx), qt.IsNil)
	c.Assert(registered(), qt.HasLen, 10)

	gitRun(t, ctx, in("app"), "worktree", "remove", in("named"))
	gitRun(t, ctx, in("app"), "worktree", "remove", in("removed"))
	c.Assert(os.RemoveAll(in("module/sub")), qt.IsNil) // The worktree is still there.
	for _, name := range []string{"plain", "deleted", "locked", "changed", "chosen"} {
		c.Assert(os.RemoveAll(in(name)), qt.IsNil)
	}
	// The repository can be on a volume that is not mounted.
	c.Assert(os.Rename(in("app"), in("elsewhere")), qt.IsNil)
	c.Assert(s.forgetWorktrees(ctx), qt.IsNil)
	c.Assert(registered(), qt.HasLen, 10)
	c.Assert(os.Rename(in("elsewhere"), in("app")), qt.IsNil)

	c.Assert(s.forgetWorktrees(ctx), qt.IsNil)
	left := registered()
	for _, name := range []string{"named", "removed", "deleted"} {
		_, found := left[name]
		c.Check(found, qt.IsFalse, qt.Commentf(name))
	}
	for _, name := range []string{"app", "plain", "locked", "changed", "chosen", "module/sub", "kept"} {
		_, found := left[name]
		c.Check(found, qt.IsTrue, qt.Commentf(name))
	}
	s.mu.Lock()
	_, known := s.contexts[resolved.ID]
	s.mu.Unlock()
	c.Assert(known, qt.IsFalse)
}
