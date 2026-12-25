package service

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/workspace"
)

// enrollFiles writes files below a new directory and returns a function for
// their paths.
func enrollFiles(t *testing.T, files map[string]string) func(string) string {
	t.Helper()
	c := qt.New(t)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	for name, text := range files {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	return in
}

// An agent asks about modules that nobody registered.
func TestEnrollModule(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	const version = "\n\ngo 1.26.11\n"
	in := enrollFiles(t, map[string]string{
		"clone/go.mod":            "module example.com/clone" + version,
		"clone/pkg/a.go":          "package pkg\n",
		"clone/tool/go.mod":       "module example.com/clone/tool" + version,
		"mono/service/go.mod":     "module example.com/service" + version,
		"mono/README.md":          "text",
		"bare/go.mod":             "module example.com/bare" + version,
		"bare/a.go":               "package bare\n",
		"text/notes.txt":          "text",
		"sdk/src/go.mod":          "module std" + version,
		"sdk/src/cmd/go.mod":      "module cmd" + version,
		"sdk/src/cmd/x/y/go.mod":  "module cmd/x/y" + version,
		"sdk/misc/go.mod":         "module misc" + version,
		"beside/app/go.mod":       "module example.com/app" + version,
		"beside/src/go.mod":       "module std" + version,
		"registered/go.mod":       "module example.com/registered" + version,
		"registered/sub/x/go.mod": "module example.com/x" + version,
	})
	for _, name := range []string{"clone", "mono", "registered/sub/x"} {
		gitRun(t, ctx, in(name), "init", "-q")
	}
	s, _ := testService(t)
	config := project.Config{Root: in("registered"), Discovery: "none"}
	c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)

	for _, test := range []struct {
		path string
		root string // that a context then has, or "" if there is no project
	}{
		{"clone/pkg/a.go", "clone"},
		{"clone/pkg/absent/b.go", "clone"},
		{"clone/tool", "clone/tool"},
		{"mono/README.md", ""},
		{"mono/service", "mono/service"},
		{"bare", "bare"},
		{"text", ""},
		{"sdk/src", ""},
		{"sdk/src/cmd", ""},
		{"sdk/src/cmd/x/y", ""},
		{"sdk/misc", ""},
		{"beside/app", "beside/app"},
	} {
		note := qt.Commentf(test.path)
		added, err := s.Enroll(ctx, in(test.path))
		c.Assert(err, qt.IsNil, note)
		c.Assert(added, qt.Equals, test.root != "", note)
		choices, err := s.Choices(ctx, in(test.path))
		if test.root == "" {
			c.Assert(codeOf(err), qt.Equals, contract.CodeUnknownContext, note)
			continue
		}
		c.Assert(err, qt.IsNil, note)
		c.Assert(choices, qt.HasLen, 1, note)
		c.Assert(choices[0].Root, qt.Equals, in(test.root), note)
	}
	projects, err := s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	roots := make(map[string]bool)
	for _, p := range projects {
		roots[p.ResolvedRoot] = true
	}
	c.Assert(projects, qt.HasLen, 5)
	// One registration covers all modules of a checkout.
	c.Assert(roots, qt.DeepEquals, map[string]bool{in("registered"): true, in("clone"): true, in("mono"): true, in("bare"): true, in("beside/app"): true})
}

// A forgotten go.mod must not make goplsd watch all temporary files, and the
// module cache has dependencies.
func TestEnrollLeavesOutSharedDirectories(t *testing.T) {
	c := qt.New(t)
	in := enrollFiles(t, map[string]string{
		"home/go.mod":       "module example.com/home\n",
		"home/user/a.go":    "package a\n",
		"temporary/go.mod":  "module example.com/temporary\n",
		"temporary/x/a.txt": "text",
	})
	s, _ := testService(t)
	s.resolver = workspace.NewResolver(testGo(t), []string{"GOMODCACHE=" + in("cache")})
	c.Assert(os.MkdirAll(in("cache/example.com/lib@v1.0.0"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(in("cache/example.com/lib@v1.0.0/go.mod"), []byte("module example.com/lib\n"), 0o600), qt.IsNil)
	for _, name := range []string{"HOME", "USERPROFILE"} {
		c.Setenv(name, in("home/user"))
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		c.Setenv(name, in("temporary"))
	}
	for _, path := range []string{"home/user/a.go", "temporary/x", "cache/example.com/lib@v1.0.0"} {
		added, err := s.Enroll(t.Context(), in(path))
		c.Check(err, qt.IsNil)
		c.Check(added, qt.IsFalse, qt.Commentf(path))
	}
}

// If Git fails for a registered project, its worktree looks unknown. It must
// not get a registration with other settings.
func TestEnrollWithABrokenRepository(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	in := enrollFiles(t, map[string]string{"app/go.mod": "module example.com/app\n\ngo 1.26.11\n"})
	gitRun(t, ctx, in("app"), "init", "-q")
	gitRun(t, ctx, in("app"), "add", ".")
	gitRun(t, ctx, in("app"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, ctx, in("app"), "worktree", "add", "-q", "--detach", in("linked"))
	s, _ := testService(t)
	config := project.Config{Root: in("app"), Discovery: "git"}
	c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	c.Assert(os.Remove(in("app/.git/HEAD")), qt.IsNil)
	for _, path := range []string{"app", "linked"} {
		_, err := s.Enroll(ctx, in(path))
		c.Check(err, qt.IsNil)
	}
	projects, err := s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 1)
}

// A bare repository has its worktrees elsewhere. A registered project beside it
// has nothing to do with them.
func TestEnrollAWorktreeOfABareRepository(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	in := enrollFiles(t, map[string]string{
		"source/go.mod":      "module example.com/source\n\ngo 1.26.11\n",
		"repos/other/go.mod": "module example.com/other\n\ngo 1.26.11\n",
	})
	gitRun(t, ctx, in("source"), "init", "-q")
	gitRun(t, ctx, in("source"), "add", ".")
	gitRun(t, ctx, in("source"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, ctx, in("source"), "clone", "-q", "--bare", ".", in("repos/new.git"))
	gitRun(t, ctx, in("repos/new.git"), "worktree", "add", "-q", "--detach", in("linked"))
	gitRun(t, ctx, in("repos/other"), "init", "-q")
	s, _ := testService(t)
	config := project.Config{Root: in("repos/other"), Discovery: "git"}
	c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	added, err := s.Enroll(ctx, in("linked"))
	c.Assert(err, qt.IsNil)
	c.Assert(added, qt.IsTrue)
	choices, err := s.Choices(ctx, in("linked"))
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)
	c.Assert(choices[0].Root, qt.Equals, in("linked"))
}

func TestRegistrationsOfDeletedClones(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	files := make(map[string]string)
	names := []string{"deleted", "deep/er/deleted", "kept", "wanted", "changed", "unmounted"}
	for _, name := range names {
		files[name+"/go.mod"] = "module example.com/m\n\ngo 1.26.11\n"
	}
	in := enrollFiles(t, files)
	s, _ := testService(t)
	enroll := func(name string) {
		t.Helper()
		added, err := s.Enroll(ctx, in(name))
		c.Assert(err, qt.IsNil)
		c.Assert(added, qt.IsTrue)
	}
	for _, name := range names {
		enroll(name)
	}
	config := project.Config{Root: in("wanted"), Discovery: "none"}
	c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	registered := func() map[string]project.Project {
		t.Helper()
		projects, err := s.registry.List(ctx)
		c.Assert(err, qt.IsNil)
		found := make(map[string]project.Project)
		for _, p := range projects {
			found[p.ResolvedRoot] = p
		}
		return found
	}
	changed := registered()[in("changed")]
	changed.DirectoryFilters = []string{"-sub"}
	_, err := s.registry.Update(ctx, changed.ID, changed.Revision, changed.Config)
	c.Assert(err, qt.IsNil)
	resolved, err := s.resolve(ctx, bridge.Selection{Root: in("deleted")})
	c.Assert(err, qt.IsNil)

	for _, name := range []string{"deleted", "deep", "wanted", "changed"} {
		c.Assert(os.RemoveAll(in(name)), qt.IsNil)
	}
	c.Assert(s.forgetWorktrees(ctx), qt.IsNil)
	left := registered()
	c.Assert(left, qt.HasLen, 4)
	for _, name := range []string{"kept", "wanted", "changed", "unmounted"} {
		_, found := left[in(name)]
		c.Check(found, qt.IsTrue, qt.Commentf(name))
	}
	s.mu.Lock()
	_, known := s.contexts[resolved.ID]
	s.mu.Unlock()
	c.Assert(known, qt.IsFalse)

	// Without its volume, a directory is missing, too.
	c.Assert(directoryGone(project.Worktree{Root: in("absent"), Volume: in("kept")}), qt.IsFalse)

	// The agent clones the repository again.
	c.Assert(os.MkdirAll(in("deleted"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(in("deleted/go.mod"), []byte(files["deleted/go.mod"]), 0o600), qt.IsNil)
	enroll("deleted")
	c.Assert(registered(), qt.HasLen, 5)
}
