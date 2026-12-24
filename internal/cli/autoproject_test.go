package cli

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/testdir"
)

func TestLaunchRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cwd string
		markers   []string
		want      string
	}{
		{name: "module from package", cwd: "one/pkg", markers: []string{"one/go.mod"}, want: "one"},
		{name: "nearest module", cwd: "one/sub", markers: []string{"one/go.mod", "one/sub/go.mod"}, want: "one/sub"},
		{name: "workspace owns nested module", cwd: "one/pkg/internal", markers: []string{"one/.git", "one/go.work", "one/pkg/go.mod"}, want: "one"},
		{name: "workspace excludes nested module", cwd: "one/other/internal", markers: []string{"one/.git", "one/go.work", "one/pkg/go.mod", "one/other/go.mod"}},
		{name: "linked checkout", cwd: "one/w1/dir", markers: []string{"one/go.work", "one/w1/.git", "one/w1/go.mod"}, want: "one/w1"},
		{name: "no parent checkout leak", cwd: "one/w1/dir", markers: []string{"one/go.mod", "one/w1/.git"}},
		{name: "single child module", cwd: "one", markers: []string{"one/.git", "one/backend/go.mod", "one/node_modules/go.mod", "one/vendor/go.mod"}, want: "one/backend"},
		{name: "never pick a sibling", cwd: "one/web", markers: []string{"one/.git", "one/backend/go.mod"}},
		{name: "ambiguous children", cwd: "one", markers: []string{"one/.git", "one/a/go.mod", "one/b/go.mod"}},
		{name: "nested checkout is separate", cwd: "one", markers: []string{"one/.git", "one/sub/.git", "one/sub/go.mod"}},
		{name: "single module further down", cwd: "one", markers: []string{"one/.git", "one/sub/app/go.mod"}, want: "one/sub/app"},
		{name: "examples below the single module", cwd: "one", markers: []string{"one/.git", "one/app/go.mod", "one/app/examples/a/go.mod", "one/web/tools/b/go.mod"}, want: "one/app"},
		{name: "ambiguous modules further down", cwd: "one", markers: []string{"one/.git", "one/a/app/go.mod", "one/b/app/go.mod"}},
		{name: "no home scan", cwd: ".", markers: []string{"go.mod", "one/go.mod"}},
		{name: "stop before home", cwd: "one", markers: []string{"go.work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			cwd := filepath.Join(home, tc.cwd)
			c.Assert(os.MkdirAll(cwd, 0o700), qt.IsNil)
			for _, name := range tc.markers {
				target := filepath.Join(home, name)
				c.Assert(os.MkdirAll(filepath.Dir(target), 0o700), qt.IsNil)
				var data []byte
				if filepath.Base(target) == "go.work" {
					data = []byte("go 1.26.11\nuse ./pkg\n")
				}
				c.Assert(os.WriteFile(target, data, 0o600), qt.IsNil)
			}
			got, err := launchRegistry(nil).launchRoot(t.Context(), cwd, home)
			c.Assert(err, qt.IsNil)
			want := tc.want
			if want != "" {
				want = filepath.Join(home, want)
			}
			c.Assert(got, qt.Equals, want)
		})
	}
}

func TestOtherModulesOfCheckout(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := t.TempDir()
	app, tool := filepath.Join(root, "app"), filepath.Join(root, "tool")
	c.Check(hasOtherModules(app, []string{app, filepath.Join(app, "examples")}, true), qt.IsFalse)
	c.Check(hasOtherModules(app, []string{app, tool}, true), qt.IsTrue)
	c.Check(hasOtherModules("", []string{app}, true), qt.IsTrue)
	c.Check(hasOtherModules("", nil, true), qt.IsFalse)
	c.Check(hasOtherModules(app, []string{app}, false), qt.IsTrue)
}

func TestAutoProjectOptIn(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	opt, err := parse("mcp", []string{"--auto-project", "--multi", "--prepare-public"})
	c.Assert(err, qt.IsNil)
	c.Assert(opt.autoProject && opt.multi && opt.preparePublic, qt.IsTrue)
	opt, err = parse("lsp", []string{"--auto-project"})
	c.Assert(err, qt.IsNil)
	c.Assert(opt.autoProject, qt.IsTrue)
	_, err = parse("lsp", nil)
	c.Assert(err, qt.IsNotNil)
	_, err = parse("lsp", []string{"--auto-project", "--root", "explicit"})
	c.Assert(err, qt.IsNotNil)
	_, err = parse("mcp", []string{"--prepare-public"})
	c.Assert(err, qt.IsNotNil)
	for _, flag := range []string{"--root", "--context", "--editor-session", "--profile"} {
		_, err = parse("mcp", []string{"--auto-project", flag, "explicit"})
		c.Check(err, qt.IsNotNil, qt.Commentf("%s", flag))
	}
	target := launchTarget{profile: project.Profile{Env: map[string]string{"GOPRIVATE": "<redacted>"}}}
	c.Check(target.allowPreparation(), qt.IsFalse)
	target.profile = project.Profile{GOWORK: "off"}
	c.Check(target.allowPreparation(), qt.IsFalse)
	target.profile = project.Profile{}
	c.Check(target.allowPreparation(), qt.IsTrue)
}

func TestLaunchRootWithColocatedModule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, member, cwd string
		selected          bool
	}{
		{name: "workspace includes root", member: ".", cwd: "pkg", selected: true},
		{name: "workspace only includes a sibling", member: "./other", cwd: "."},
		{name: "package in excluded root", member: "./other", cwd: "pkg"},
		{name: "single child excludes its own module", member: "./other", cwd: ".."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			repo := filepath.Join(home, "repo")
			root := filepath.Join(repo, "nested")
			c.Assert(os.MkdirAll(filepath.Join(root, "pkg"), 0o700), qt.IsNil)
			c.Assert(os.Mkdir(filepath.Join(repo, ".git"), 0o700), qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), nil, 0o600), qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26\nuse "+tc.member+"\n"), 0o600), qt.IsNil)
			got, err := launchRegistry(nil).launchRoot(t.Context(), filepath.Join(root, tc.cwd), home)
			c.Assert(err, qt.IsNil)
			want := ""
			if tc.selected {
				want = root
			}
			c.Check(got, qt.Equals, want)
		})
	}
}

func TestLaunchRootWithAliasedMember(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	root := filepath.Join(home, "repo")
	module := filepath.Join(root, "actual")
	c.Assert(os.MkdirAll(module, 0o700), qt.IsNil)
	if err := os.Symlink(module, filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	c.Assert(os.WriteFile(filepath.Join(module, "go.mod"), nil, 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.work"), []byte("go 1.26\nuse ./alias\n"), 0o600), qt.IsNil)
	got, err := launchRegistry(nil).launchRoot(t.Context(), module, home)
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.Equals, root)
}

func TestAutoProjectRegisteredWorkspace(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	parent := filepath.Join(home, "repo")
	child := filepath.Join(parent, "pkg")
	c.Assert(os.MkdirAll(child, 0o700), qt.IsNil)
	work := filepath.Join(parent, "go.work")
	c.Assert(os.WriteFile(work, []byte("go 1.26\nuse ./pkg\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(child, "go.mod"), []byte("module example.test/child\n"), 0o600), qt.IsNil)
	for _, tc := range []struct {
		name, gowork, want string
	}{
		{name: "automatic", want: parent},
		{name: "off", gowork: "off", want: child},
		{name: "explicit", gowork: work, want: parent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			profile := project.Profile{GOWORK: tc.gowork, Tags: []string{"preserved"}}
			projects := launchRegistry{registeredCheckout(parent, profile)}
			root, err := projects.launchRoot(t.Context(), child, home)
			c.Assert(err, qt.IsNil)
			c.Assert(root, qt.Equals, tc.want)
			// A covered child must not contact the runtime for project.add.
			selected, err := projects.registerRoot(t.Context(), filepath.Join(home, "no-runtime"), root)
			c.Assert(err, qt.IsNil)
			c.Check(selected.root, qt.Equals, tc.want)
			c.Check(selected.profile, qt.DeepEquals, profile)
			if tc.gowork == work {
				// Launching in the child across a checkout boundary still
				// prepares the workspace chosen by its explicit profile.
				selected, err = projects.registeredRoot(t.Context(), child)
				c.Assert(err, qt.IsNil)
				c.Check(selected.root, qt.Equals, parent)
				c.Check(selected.allowPreparation(), qt.IsTrue)
			}
		})
	}
}

func registeredCheckout(root string, profile project.Profile) project.Project {
	cfg := project.Config{
		Root: root, Discovery: "none", DefaultProfile: "default",
		Profiles: map[string]project.Profile{"default": profile},
	}
	return project.Project{ResolvedRoot: root, Available: true, Config: cfg}
}

func TestAutoProjectDiscoveryFailureStaysOffline(t *testing.T) {
	c := qt.New(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	owner := filepath.Join(home, "owner")
	linked := filepath.Join(home, "other")
	c.Assert(os.MkdirAll(owner, 0o700), qt.IsNil)
	c.Assert(os.MkdirAll(linked, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: ../owner/.git/worktrees/other\n"), 0o600), qt.IsNil)
	private := registeredCheckout(owner, project.Profile{Env: map[string]string{"GOPRIVATE": "<redacted>"}})
	private.Discovery = "git"
	t.Setenv("PATH", home) // The configured Git executable is not available.
	projects := launchRegistry{private}
	selected, err := projects.registerRoot(t.Context(), filepath.Join(home, "no-runtime"), linked)
	c.Assert(err, qt.IsNil)
	c.Check(selected.root, qt.Equals, "")
	c.Check(selected.allowPreparation(), qt.IsFalse)
	// A known registration can still attach offline. Discovery must
	// suppress preparation regardless of the ordering of the list.
	known := registeredCheckout(linked, project.Profile{})
	for _, list := range []launchRegistry{{private, known}, {known, private}} {
		selected, err = list.registeredRoot(t.Context(), linked)
		c.Assert(err, qt.IsNil)
		c.Check(selected.root, qt.Equals, linked)
		c.Check(selected.allowPreparation(), qt.IsFalse)
	}
	// A disconnected main checkout yields an empty roster without an
	// error. It still cannot rule out ownership of a linked worktree.
	c.Assert(os.Remove(owner), qt.IsNil)
	projects[0].Available = false
	selected, err = projects.registerRoot(t.Context(), filepath.Join(home, "no-runtime"), linked)
	c.Assert(err, qt.IsNil)
	c.Check(selected.root, qt.Equals, "")
	c.Check(selected.allowPreparation(), qt.IsFalse)
	selected, err = projects.registeredRoot(t.Context(), home)
	c.Assert(err, qt.IsNil)
	c.Check(selected.allowPreparation(), qt.IsTrue)
}

// The service later removes a registration of a deleted worktree only if the
// launcher made it on its own.
func TestLauncherMarksItsRegistrations(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for _, name := range []string{".git/HEAD", "a/go.mod", "b/go.mod"} {
		c.Assert(os.MkdirAll(filepath.Dir(filepath.Join(base, name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(base, name), nil, 0o600), qt.IsNil)
	}
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gdc-"+rand.Text()[:12]) // short enough for a socket
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	listener, err := localipc.Listen(runtimeDir, service.SocketName)
	c.Assert(err, qt.IsNil)

	requests := make(chan service.Request, 8)
	stopped := make(chan struct{})
	answer := func(conn net.Conn) {
		defer func() { c.Check(conn.Close(), qt.IsNil) }()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		c.Check(err, qt.IsNil)
		var request service.Request
		c.Check(json.Unmarshal(line, &request), qt.IsNil)
		requests <- request
		c.Check(json.NewEncoder(conn).Encode(service.Response{Version: service.ProtocolVersion, Result: []string{}}), qt.IsNil)
	}
	go func() {
		defer close(stopped)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			answer(conn)
		}
	}()
	root := filepath.Join(base, "a")
	_, err = launchRegistry{}.registerRoot(t.Context(), runtimeDir, root)
	c.Check(err, qt.IsNil)
	_, err = launchRegistry{}.addCheckout(t.Context(), runtimeDir, root, root)
	c.Check(err, qt.IsNil)
	c.Assert(listener.Close(), qt.IsNil)
	<-stopped
	close(requests)
	var added []string
	for request := range requests {
		if request.Operation == "project.add" {
			c.Check(request.Automatic, qt.IsTrue)
			added = append(added, request.Config.Root)
		}
	}
	c.Assert(added, qt.DeepEquals, []string{root, base})
}
