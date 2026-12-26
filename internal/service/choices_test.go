package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// Automatic registrations cover one checkout. A path in another worktree of its
// repository works as if a session had started there.
func TestChoicesAddAWorktreeBesideAProject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	write := func(name, text string) {
		t.Helper()
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	for _, repository := range []string{"app", "free"} {
		write(repository+"/README.md", "# Project\n")
		write(repository+"/go/go.mod", "module example.com/"+repository+"\n\ngo 1.26.11\n")
		write(repository+"/go/pkg/a.go", "package pkg\n")
		write(repository+"/go/all/go.work", "go 1.26.11\n\nuse ..\n")
		write(repository+"/tools/go.mod", "module example.com/"+repository+"/tools\n\ngo 1.26.11\n")
		gitRun(t, ctx, in(repository), "init", "-q")
		gitRun(t, ctx, in(repository), "add", ".")
		gitRun(t, ctx, in(repository), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
		gitRun(t, ctx, in(repository), "worktree", "add", "-q", "--detach", in(repository+"-fix"))
	}
	// This directory claims to be a worktree, but Git does not list it.
	write("claims/go.mod", "module example.com/claims\n\ngo 1.26.11\n")
	write("claims/.git", "gitdir: "+in("app/.git")+"\n")

	registered := func(s *Service) map[string]project.Config {
		t.Helper()
		projects, err := s.registry.List(ctx)
		c.Assert(err, qt.IsNil)
		found := make(map[string]project.Config)
		for _, p := range projects {
			found[p.ResolvedRoot] = p.Config
		}
		return found
	}
	add := func(s *Service, config project.Config) {
		t.Helper()
		config.Discovery = "none"
		c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	}
	rootOf := func(s *Service, path string) string {
		t.Helper()
		choices, err := s.Choices(ctx, path)
		c.Assert(err, qt.IsNil, qt.Commentf(path))
		c.Assert(choices, qt.HasLen, 1, qt.Commentf(path))
		c.Assert(choices[0].Failure, qt.IsNil, qt.Commentf(path))
		resolved, err := s.resolve(ctx, bridge.Selection{Root: choices[0].Root})
		c.Assert(err, qt.IsNil)
		c.Assert(resolved.ID, qt.Equals, choices[0].ContextID)
		return choices[0].Root
	}

	s, factory := testService(t)
	add(s, project.Config{Root: in("app/go"), DefaultProfile: "work", DirectoryFilters: []string{"-pkg/generated"}, PermittedEditRoots: []string{in("app/tools")},
		Profiles: map[string]project.Profile{"work": {Tags: []string{"special"}, GOWORK: in("app/go/all/go.work")}}})
	for _, path := range []string{"free-fix/go", "claims", "app-fix/README.md", "app/README.md"} {
		_, err := s.Choices(ctx, in(path))
		c.Assert(failureData(err).Code, qt.Equals, contract.CodeUnknownContext, qt.Commentf(path))
	}
	c.Assert(registered(s), qt.HasLen, 1)
	c.Assert(rootOf(s, in("app-fix/go/pkg/a.go")), qt.Equals, in("app-fix/go"))
	c.Assert(rootOf(s, in("app-fix/go")), qt.Equals, in("app-fix/go"))
	c.Assert(registered(s), qt.HasLen, 2)
	c.Assert(registered(s)[in("app-fix/go")], qt.DeepEquals, project.Config{Name: "go", Root: in("app-fix/go"), Discovery: "none", DefaultProfile: "work", DirectoryFilters: []string{"-pkg/generated"},
		Profiles: map[string]project.Profile{"work": {Tags: []string{"special"}, GOWORK: in("app-fix/go/all/go.work")}}})
	// Another module of the worktree is a project of its own.
	c.Assert(rootOf(s, in("app-fix/tools")), qt.Equals, in("app-fix/tools"))
	c.Assert(registered(s)[in("app-fix/tools")].DefaultProfile, qt.Equals, "default")
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))

	// The session can also have started in the worktree.
	s, _ = testService(t)
	add(s, project.Config{Root: in("app-fix/go")})
	add(s, project.Config{Root: in("app-fix/tools")})
	c.Assert(rootOf(s, in("app/tools")), qt.Equals, in("app/tools"))
	write("app/other/go.mod", "module example.com/app/other\n\ngo 1.26.11\n")
	c.Assert(rootOf(s, in("app/other")), qt.Equals, in("app/other"))
	c.Assert(registered(s), qt.HasLen, 4)

	// Another client can add the same worktree with other settings.
	s, _ = testService(t)
	add(s, project.Config{Root: in("app/go")})
	projects, err := s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	add(s, project.Config{Root: in("app-fix/go"), Profiles: map[string]project.Profile{"default": {Tags: []string{"other"}}}})
	added, err := s.addWorktree(ctx, projects, in("app-fix/go"), true)
	c.Assert(err, qt.IsNil)
	c.Assert(added, qt.IsTrue)
	c.Assert(registered(s)[in("app-fix/go")].Profiles["default"].Tags, qt.DeepEquals, []string{"other"})

	// The settings can change while Git runs.
	s, _ = testService(t)
	add(s, project.Config{Root: in("app/go")})
	projects, err = s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	_, err = s.registry.Update(ctx, projects[0].ID, projects[0].Revision, project.Config{Root: in("app/go"), Discovery: "none", DirectoryFilters: []string{"-pkg"}})
	c.Assert(err, qt.IsNil)
	_, err = s.addWorktree(ctx, projects, in("app-fix/go"), true)
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeStaleGeneration)
	current, err := s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	_, err = s.addWorktree(ctx, append(current, project.Project{ID: "removed"}), in("app-fix/go"), true)
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeStaleGeneration)
	c.Assert(registered(s), qt.HasLen, 1)
	targets, err := s.targetsAt(ctx, projects, in("app-fix/go"), true)
	c.Assert(err, qt.IsNil)
	c.Assert(targets, qt.HasLen, 1)
	c.Assert(registered(s)[in("app-fix/go")].DirectoryFilters, qt.DeepEquals, []string{"-pkg"})

	// A repository inside a worktree is not a part of it.
	write("app-fix/foreign/go.mod", "module example.com/foreign\n\ngo 1.26.11\n")
	gitRun(t, ctx, in("app-fix/foreign"), "init", "-q")
	_, err = s.Choices(ctx, in("app-fix/foreign"))
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeUnknownContext)

	// Several checkouts can have a registration of the same project.
	tagged := func(tag string) map[string]project.Profile {
		return map[string]project.Profile{"default": {Tags: []string{tag}}}
	}
	for _, name := range []string{"app-two", "app-three"} {
		gitRun(t, ctx, in("app"), "worktree", "add", "-q", "--detach", in(name))
	}
	s, _ = testService(t)
	add(s, project.Config{Root: in("app-fix/go"), Profiles: tagged("fix")})
	add(s, project.Config{Root: in("app-two/go"), Profiles: tagged("two")})
	_, err = s.Choices(ctx, in("app-three/go"))
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeAmbiguousContext)
	c.Assert(registered(s), qt.HasLen, 2)
	// The one that decides can be new.
	projects, err = s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	add(s, project.Config{Root: in("app/go"), Profiles: tagged("main")})
	_, err = s.addWorktree(ctx, projects[:1], in("app-three/go"), true)
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeStaleGeneration)
	c.Assert(rootOf(s, in("app-three/go")), qt.Equals, in("app-three/go"))
	c.Assert(registered(s)[in("app-three/go")].Profiles, qt.DeepEquals, tagged("main"))

	s, _ = testService(t)
	add(s, project.Config{Root: in("app-fix/go"), Profiles: tagged("same")})
	add(s, project.Config{Root: in("app-two/go"), Profiles: tagged("same")})
	c.Assert(rootOf(s, in("app-three/go")), qt.Equals, in("app-three/go"))
	c.Assert(registered(s)[in("app-three/go")].Profiles, qt.DeepEquals, tagged("same"))

	// A project inside another one has its own settings.
	for _, name := range []string{"app/go/inner", "app-three/go/inner"} {
		write(name+"/go.mod", "module example.com/app/inner\n\ngo 1.26.11\n")
	}
	for _, order := range [][]string{{"app/go", "app/go/inner"}, {"app/go/inner", "app/go"}} {
		s, _ = testService(t)
		for _, name := range order {
			add(s, project.Config{Root: in(name), Profiles: tagged(filepath.Base(name))})
		}
		c.Assert(rootOf(s, in("app-three/go/inner")), qt.Equals, in("app-three/go/inner"))
		c.Assert(registered(s)[in("app-three/go/inner")].Profiles, qt.DeepEquals, tagged("inner"))
	}

	// The environment of a profile can select the workspace file, too.
	selected := project.Config{Profiles: map[string]project.Profile{"work": {Env: map[string]string{"GOWORK": in("app/go/all/go.work"), "GOFLAGS": "-v"}}}}
	c.Assert(inWorktree(selected, in("app/go"), in("app-fix/go")).Profiles["work"].Env, qt.DeepEquals, map[string]string{"GOWORK": in("app-fix/go/all/go.work"), "GOFLAGS": "-v"})
	c.Assert(selected.Profiles["work"].Env["GOWORK"], qt.Equals, in("app/go/all/go.work"))

	// Only a workspace file of the repository has a counterpart.
	outside := map[string]project.Profile{"outside": {GOWORK: in("free/go/all/go.work")}, "off": {GOWORK: "off"}, "found": {}, "environment": {Env: map[string]string{"GOWORK": "off"}}}
	c.Assert(inWorktree(project.Config{Profiles: outside}, in("app/go"), in("app-fix/go")).Profiles, qt.DeepEquals, outside)

	ended, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.addWorktree(ended, projects, in("app-fix/go"), true)
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeCancelled)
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

// A profile can name a workspace file outside the repository. Its use directives
// are for the main checkout, so a worktree must not get its answers from there.
func TestChoicesInAWorktreeNeverUseTheMainCheckout(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	write := func(name, text string) {
		t.Helper()
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	write("app/README.md", "# Project\n")
	write("app/docs/index.md", "# Docs\n")
	for _, module := range []string{"go", "tools", "frontend"} {
		write("app/"+module+"/go.mod", "module example.com/app/"+module+"\n\ngo 1.26.11\n")
		write("app/"+module+"/pkg/a.go", "package pkg\n")
	}
	gitRun(t, ctx, in("app"), "init", "-q")
	gitRun(t, ctx, in("app"), "add", ".")
	gitRun(t, ctx, in("app"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	worktrees := []string{"app/.claude/worktrees/inner", "beside"}
	for _, name := range worktrees {
		gitRun(t, ctx, in("app"), "worktree", "add", "-q", "--detach", in(name))
	}
	write("one/go.work", "go 1.26.11\n\nuse "+strconv.Quote(filepath.ToSlash(in("app/go")))+"\n")
	write("two/go.work", "go 1.26.11\n\nuse "+strconv.Quote(filepath.ToSlash(in("app/go")))+"\nuse "+strconv.Quote(filepath.ToSlash(in("app/tools")))+"\n")

	modulesAt := func(s *Service, path string) []string {
		t.Helper()
		choices, err := s.Choices(ctx, in(path))
		c.Assert(err, qt.IsNil, qt.Commentf(path))
		c.Assert(choices, qt.HasLen, 1, qt.Commentf(path))
		c.Assert(choices[0].Failure, qt.IsNil, qt.Commentf(path))
		resolved, err := s.resolve(ctx, bridge.Selection{Root: choices[0].Root})
		c.Assert(err, qt.IsNil)
		c.Assert(resolved.ID, qt.Equals, choices[0].ContextID)
		var modules []string
		for _, module := range resolved.Modules {
			relative, err := filepath.Rel(base, module.Directory)
			c.Assert(err, qt.IsNil)
			modules = append(modules, filepath.ToSlash(relative))
		}
		return modules
	}
	service := func(file string) *Service {
		s, _ := testService(t)
		config := project.Config{Root: in("app"), Discovery: "none", DirectoryFilters: []string{"-", "+go", "+tools/pkg"},
			Profiles: map[string]project.Profile{"default": {GOWORK: in(file)}}}
		c.Assert(s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
		return s
	}

	s := service("one/go.work")
	c.Assert(modulesAt(s, "app"), qt.DeepEquals, []string{"app/go"})
	c.Assert(modulesAt(s, "app/go/pkg/a.go"), qt.DeepEquals, []string{"app/go"})
	c.Assert(modulesAt(s, "app/tools"), qt.DeepEquals, []string{"app/tools"})
	// The user can see that the file of the profile has no effect there.
	for directory, want := range map[string]string{"app": "", "app/.claude/worktrees/inner/go": in("one/go.work")} {
		inspected := s.doctor(ctx, bridge.Selection{Root: in(directory)}).Context
		c.Assert(inspected, qt.IsNotNil)
		c.Assert(inspected.UnusedWorkspaceFile, qt.Equals, want, qt.Commentf(directory))
		c.Assert(inspected.Profile.Configured["gowork"], qt.Equals, in("one/go.work"))
	}
	// The filters of the project are for its own directory.
	for directory, want := range map[string]string{
		"app": `["-","+go","+tools/pkg"]`, "app/tools": `["-","+pkg"]`, "beside/go": `[]`, "app/.claude/worktrees/inner/tools": `["-","+pkg"]`,
	} {
		choices, err := s.Choices(ctx, in(directory))
		c.Assert(err, qt.IsNil)
		resolved, err := s.resolve(ctx, bridge.Selection{Root: choices[0].Root})
		c.Assert(err, qt.IsNil)
		c.Assert(string(resolved.Profile.Settings["directoryFilters"]), qt.Equals, want, qt.Commentf(directory))
	}
	for _, name := range worktrees {
		c.Assert(modulesAt(s, name+"/go/pkg/a.go"), qt.DeepEquals, []string{name + "/go"})
		c.Assert(modulesAt(s, name+"/tools"), qt.DeepEquals, []string{name + "/tools"})
		// The file names one module, so there is nothing to choose.
		c.Assert(modulesAt(s, name), qt.DeepEquals, []string{name + "/go"})
		c.Assert(modulesAt(s, name+"/docs"), qt.DeepEquals, []string{name + "/go"})
	}

	s = service("two/go.work")
	c.Assert(modulesAt(s, "app"), qt.DeepEquals, []string{"app/go", "app/tools"})
	for _, name := range worktrees {
		c.Assert(modulesAt(s, name+"/tools"), qt.DeepEquals, []string{name + "/tools"})
		_, err := s.Choices(ctx, in(name))
		c.Assert(failureData(err).Code, qt.Equals, contract.CodeUnknownContext, qt.Commentf(name))
	}
}
