package service

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// A project can be a subdirectory of its repository. An agent has to find it
// there and in every worktree.
func TestChoicesOfAProjectInASubdirectory(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	repository, linked, other := filepath.Join(base, "repository"), filepath.Join(base, "linked"), filepath.Join(base, "other")
	for name, text := range map[string]string{
		"repository/README.md":         "# Project\n",
		"repository/go/go.mod":         "module example.com/app\n\ngo 1.26.11\n",
		"repository/go/pkg/a.go":       "package pkg\n",
		"repository/tools/gen/go.mod":  "module example.com/tools/gen\n\ngo 1.26.11\n",
		"repository/tools/gen/main.go": "package main\n",
		"other/go.mod":                 "module example.com/other\n\ngo 1.26.11\n",
		"free/go.mod":                  "module example.com/free\n\ngo 1.26.11\n",
	} {
		path := filepath.Join(base, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, repository, "init", "-q")
	gitRun(t, ctx, repository, "add", ".")
	gitRun(t, ctx, repository, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, ctx, repository, "worktree", "add", "-q", "--detach", linked)
	s, factory := testService(t)
	for root, discovery := range map[string]string{filepath.Join(repository, "go"): "git", other: "none"} {
		added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: discovery}})
		c.Assert(added.Error, qt.IsNil)
	}
	roots := func(path string) []string {
		t.Helper()
		choices, err := s.Choices(ctx, path)
		c.Assert(err, qt.IsNil, qt.Commentf("%s", path))
		var found []string
		for _, choice := range choices {
			found = append(found, choice.Root)
			resolved, err := s.resolve(ctx, bridge.Selection{Root: choice.Root})
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.ID, qt.Equals, choice.ContextID, qt.Commentf("a session in that directory has the same context"))
		}
		return found
	}
	module, child := filepath.Join(repository, "go"), filepath.Join(linked, "go")
	c.Assert(roots(""), qt.DeepEquals, []string{child, other, module})
	c.Assert(roots(filepath.Join(module, "pkg", "a.go")), qt.DeepEquals, []string{module})
	c.Assert(roots(filepath.Join(child, "pkg")), qt.DeepEquals, []string{child})
	c.Assert(roots(filepath.Join(child, "new", "b.go")), qt.DeepEquals, []string{child})
	c.Assert(roots(watch.PathURI(filepath.Join(other, "go.mod"))), qt.DeepEquals, []string{other})
	generator := filepath.Join(linked, "tools", "gen")
	c.Assert(roots(filepath.Join(generator, "main.go")), qt.DeepEquals, []string{generator})
	for path, code := range map[string]contract.Code{
		filepath.Join(base, "free", "a.go"):    contract.CodeUnknownContext,
		filepath.Join(repository, "README.md"): contract.CodeUnknownContext,
		"pkg/a.go":                             contract.CodeInvalidConfiguration,
	} {
		_, err := s.Choices(ctx, path)
		c.Assert(failureData(err).Code, qt.Equals, code, qt.Commentf("%s", path))
	}
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}
