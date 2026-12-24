package service

import (
	"context"
	"fmt"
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

// Two projects can share a repository. A path belongs to the project around it.
func TestChoicesOfProjectsInOneRepository(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	repository, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	linked := filepath.Join(filepath.Dir(repository), "linked")
	for _, name := range []string{"a", "b", "c"} {
		c.Assert(os.MkdirAll(filepath.Join(repository, name, "pkg"), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(repository, name, "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(repository, name, "pkg", "a.go"), []byte("package pkg\n"), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, repository, "init", "-q")
	gitRun(t, ctx, repository, "add", ".")
	gitRun(t, ctx, repository, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, ctx, repository, "worktree", "add", "-q", "--detach", linked)
	s, _ := testService(t)
	for _, name := range []string{"a", "b"} {
		added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: filepath.Join(repository, name), Discovery: "git", DefaultProfile: "only-" + name,
			// The Go program of the second profile does not exist.
			Profiles: map[string]project.Profile{"only-" + name: {}, "broken": {Go: filepath.Join(repository, "missing", "go")}},
		}})
		c.Assert(added.Error, qt.IsNil)
	}
	for _, name := range []string{"a", "b"} {
		for _, checkout := range []string{repository, linked} {
			root := filepath.Join(checkout, name)
			choices, err := s.Choices(ctx, filepath.Join(root, "pkg", "a.go"))
			c.Assert(err, qt.IsNil)
			c.Assert(choices, qt.HasLen, 2)
			c.Assert(choices[0].Profile, qt.Equals, "broken")
			c.Assert(choices[0].Failure, qt.IsNotNil)
			c.Assert(choices[1].Root, qt.Equals, root)
			c.Assert(choices[1].Profile, qt.Equals, "only-"+name)
		}
	}
	_, err = s.Choices(ctx, filepath.Join(repository, "c", "pkg"))
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeAmbiguousContext)

	// Only modules that a call can select are offered. With one registration,
	// these are all of its checkouts.
	for _, checkout := range []string{repository, linked} {
		in := func(name string) string { return filepath.Join(checkout, name) }
		c.Check(s.served(ctx, []string{in("a"), in("b"), in("c")}), qt.DeepEquals, []string{in("a"), in("b")})
		single, _ := testService(t)
		added := single.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: filepath.Join(repository, "a"), Discovery: "git"}})
		c.Assert(added.Error, qt.IsNil)
		// A directory with only a go.work file is one too.
		c.Assert(os.MkdirAll(in("work"), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(in("work"), "go.work"), []byte("go 1.26.11\n\nuse ../c\n"), 0o600), qt.IsNil)
		c.Check(single.served(ctx, []string{in("b"), in("c"), in("work")}), qt.DeepEquals, []string{in("b"), in("c"), in("work")})
		whole, _ := testService(t)
		added = whole.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: repository, Discovery: "git"}})
		c.Assert(added.Error, qt.IsNil)
		// The session of c already covers its go.work file.
		member, _ := testService(t)
		added = member.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: filepath.Join(repository, "c"), Discovery: "git",
			DefaultProfile: "work", Profiles: map[string]project.Profile{"work": {GOWORK: filepath.Join(repository, "work", "go.work")}}}})
		c.Assert(added.Error, qt.IsNil)
		if checkout == repository {
			choices, err := member.Choices(ctx, in("work"))
			c.Assert(err, qt.IsNil)
			c.Check(choices[0].Root, qt.Equals, in("c"))
		}
		for _, s := range []*Service{single, whole} {
			for _, name := range []string{"c", "work"} {
				choices, err := s.Choices(ctx, in(name))
				c.Assert(err, qt.IsNil)
				c.Check(choices[0].Failure, qt.IsNil)
				c.Check(choices[0].Root, qt.Equals, in(name))
			}
		}
	}

	// The short list names each project once. The contexts are those of its
	// own directory, and a profile that does not work is left out.
	projects, err := s.Projects(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 2)
	for i, name := range []string{"a", "b"} {
		choices, err := s.Choices(ctx, filepath.Join(repository, name))
		c.Assert(err, qt.IsNil)
		c.Assert(projects[i], qt.DeepEquals, bridge.Project{Root: filepath.Join(repository, name), Worktrees: 1, Contexts: choices[1:]})
	}
	c.Assert(os.RemoveAll(filepath.Join(repository, "a")), qt.IsNil)
	projects, err = s.Projects(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 2)
	c.Assert(projects[0].Contexts, qt.HasLen, 0)
	c.Assert(projects[1].Contexts, qt.HasLen, 1)
}

func TestChoicesWithoutAUsableProfileGiveTheReason(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	s, _ := testService(t)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", DefaultProfile: "broken",
		Profiles: map[string]project.Profile{"broken": {Go: filepath.Join(root, "missing", "go")}},
	}})
	c.Assert(added.Error, qt.IsNil)
	_, err = s.Choices(t.Context(), root)
	c.Assert(err, qt.IsNotNil)
	c.Assert(failureData(err).Code, qt.Not(qt.Equals), contract.CodeUnknownContext)
	choices, err := s.Choices(t.Context(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 0)
}

func TestChoicesOfAPathNameFailingProfiles(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/app\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	s, _ := testService(t)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
		Root: root, Discovery: "none", DefaultProfile: "broken",
		Profiles: map[string]project.Profile{"broken": {Go: filepath.Join(root, "missing", "go")}, "works": {}},
	}})
	c.Assert(added.Error, qt.IsNil)
	choices, err := s.Choices(t.Context(), root)
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 2)
	c.Assert(choices[0].Profile, qt.Equals, "broken")
	c.Assert(choices[0].Default, qt.IsTrue)
	c.Assert(choices[0].Root, qt.Equals, root)
	c.Assert(choices[0].Failure, qt.IsNotNil)
	c.Assert(choices[1].Profile, qt.Equals, "works")
	c.Assert(choices[1].Failure, qt.IsNil)
	choices, err = s.Choices(t.Context(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)
}

func TestInterruptedChoicesKeepTheCause(t *testing.T) {
	c := qt.New(t)
	c.Assert(failureData(interrupted(fmt.Errorf("list: %w", context.DeadlineExceeded))).Code, qt.Equals, contract.CodeTimeout)
	c.Assert(failureData(interrupted(context.Canceled)).Code, qt.Equals, contract.CodeCancelled)
}
