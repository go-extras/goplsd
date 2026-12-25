package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// slowFactory never finishes a build.
type slowFactory struct {
	opens   atomic.Int32
	started chan struct{}
	stopped chan error
}

func newSlowFactory() *slowFactory {
	return &slowFactory{started: make(chan struct{}, 8), stopped: make(chan error, 8)}
}

func (f *slowFactory) Open(ctx context.Context, _ manager.Spec, _ uint64, _ *watch.Set) (manager.Session, error) {
	f.opens.Add(1)
	f.started <- struct{}{}
	<-ctx.Done()
	f.stopped <- ctx.Err()
	return nil, ctx.Err()
}

func aheadFiles(t *testing.T) func(string) string {
	t.Helper()
	const version = "\n\ngo 1.26.11\n"
	in := enrollFiles(t, map[string]string{
		"app/go.mod":     "module example.com/app" + version,
		"app/pkg/a.go":   "package pkg\n",
		"other/go.mod":   "module example.com/other" + version,
		"other/a.go":     "package other\n",
		"unknown/go.mod": "module example.com/unknown" + version,
		"unknown/a.go":   "package unknown\n",
		"text/notes.txt": "text",
	})
	commitWithWorktree(t, in("app"), in("app-fix"))
	return in
}

func commitWithWorktree(t *testing.T, root, worktree string) {
	t.Helper()
	gitRun(t, t.Context(), root, "init", "-q")
	gitRun(t, t.Context(), root, "add", ".")
	gitRun(t, t.Context(), root, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, t.Context(), root, "worktree", "add", "-q", "--detach", worktree)
}

func addProjects(t *testing.T, s *Service, roots ...string) {
	t.Helper()
	for _, root := range roots {
		config := project.Config{Root: root, Discovery: "git"}
		if response := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &config}); response.Error != nil {
			t.Fatal(response.Error)
		}
	}
}

func TestLoadAheadOfTheFirstQuestion(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx := t.Context()
	in := aheadFiles(t)
	s, factory := testService(t)
	addProjects(t, s, in("app"))

	// Nobody asked goplsd to register this module, and the rest is no module.
	c.Assert(codeOf(s.LoadAhead(ctx, in("unknown"))), qt.Equals, contract.CodeUnknownContext)
	c.Assert(s.LoadAhead(ctx, in("text")), qt.IsNil)
	c.Assert(s.LoadAhead(ctx, in("absent")), qt.IsNil)
	c.Assert(s.LoadAhead(ctx, "app"), qt.IsNil)
	c.Assert(s.LoadAhead(ctx, in("app/pkg")), qt.IsNil) // A part of a module has no turn of its own.
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	projects, err := s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 1)

	// This factory has no working engine, so its error tells that the load began.
	c.Assert(codeOf(s.LoadAhead(ctx, in("app-fix"))), qt.Equals, contract.CodeBackendFailure)
	opens := factory.opens.Load()
	c.Assert(opens, qt.Not(qt.Equals), int32(0))
	c.Assert(s.LoadAhead(ctx, in("app-fix")), qt.IsNil) // Too early.
	c.Assert(factory.opens.Load(), qt.Equals, opens)
	status := s.manager.Status()
	c.Assert(status.Contexts, qt.HasLen, 1)

	// The first question of a client is about the same context.
	choices, err := s.Choices(ctx, in("app-fix/pkg/a.go"))
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)
	c.Assert(status.Contexts[0].ContextID, qt.Equals, choices[0].ContextID)
	c.Assert(s.Loaded(ctx, bridge.Selection{Root: in("app-fix")}), qt.IsFalse) // It failed.
	c.Assert(choices[0].Root, qt.Equals, in("app-fix"))
}

func TestLoadsAheadLeaveRoom(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := aheadFiles(t)
	factory := newSlowFactory()
	s := testServiceOf(t, t.TempDir(), factory, func(*Config) {})
	addProjects(t, s, in("app"), in("other"))
	loaded := make(chan error, 1)
	go func() { loaded <- s.LoadAhead(t.Context(), in("app")) }()
	<-factory.started

	// The second of two builds is for a client.
	c.Assert(s.LoadAhead(t.Context(), in("other")), qt.IsNil)
	c.Assert(factory.opens.Load(), qt.Equals, int32(1))

	// An upgrade does not wait for a load that no client needs, and none begins
	// before the end of the upgrade.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resume, err := s.pauseAdmission(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(<-loaded, qt.IsNotNil)
	c.Assert(s.LoadAhead(t.Context(), in("other")), qt.IsNil)
	resume()
	c.Assert(factory.opens.Load(), qt.Equals, int32(1))

	// The first build goes on, so the other one would take the last place.
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("other"))), qt.Equals, contract.CodeOverloaded)
	c.Assert(factory.opens.Load(), qt.Equals, int32(1))
	contexts := s.manager.Status().Contexts
	c.Assert(contexts, qt.HasLen, 1)
	c.Assert(s.manager.Remove(ctx, contexts[0].ContextID), qt.IsNil)
	clear(s.ahead.asked)
	go func() { loaded <- s.LoadAhead(t.Context(), in("other")) }()
	<-factory.started
	s.ahead.pause()
	c.Assert(<-loaded, qt.IsNotNil)
}

func TestLoadsAheadLimit(t *testing.T) {
	c := qt.New(t)
	for builds, want := range []int{0, 0, 1, 1, 1, 1, 2, 2, 2, 3} {
		c.Assert(loadsAheadLimit(builds), qt.Equals, want, qt.Commentf("%d builds", builds))
	}
}

// A changed go.mod file gives the project a new context. The clients of the old
// one keep it until they ask again.
func TestLoadAheadKeepsAnOlderContext(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := aheadFiles(t)
	s, factory := testService(t)
	addProjects(t, s, in("app"))
	old, err := s.resolve(t.Context(), bridge.Selection{Root: in("app")})
	c.Assert(err, qt.IsNil)
	release, err := s.holdResolution(*old)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(in("app/go.mod"), []byte("module example.com/changed\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(s.LoadAhead(t.Context(), in("app")), qt.IsNil)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	c.Assert(s.contexts[old.ID].Pins, qt.Equals, 1)

	release()
	clear(s.ahead.asked)
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("app"))), qt.Equals, contract.CodeBackendFailure)
	_, known := s.contexts[old.ID]
	c.Assert(known, qt.IsTrue) // Only a client replaces it.

	// A failed context without clients does not count.
	c.Assert(os.WriteFile(in("app/go.mod"), []byte("module example.com/again\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	clear(s.ahead.asked)
	opens := factory.opens.Load()
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("app"))), qt.Equals, contract.CodeBackendFailure)
	c.Assert(factory.opens.Load() > opens, qt.IsTrue)
}

func TestAnyLoaded(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		states string
		want   bool
	}{
		{"", false},
		{"ready", true},
		{"idle", true}, // without clients
		{"failed", false},
		{"initializing", false},
		{"closing ready", true},
		{"ready closing", true},
		{"ready creating", false}, // The configuration has changed.
		{"idle initializing", false},
		{"loading ready", false},
	} {
		t.Run(test.states, func(t *testing.T) {
			qt.New(t).Assert(anyLoaded(strings.Fields(test.states)), qt.Equals, test.want)
		})
	}
}

func TestLoadedState(t *testing.T) {
	c := qt.New(t)
	c.Assert(loadedState(manager.ContextStatus{State: "degraded", Registrations: 1}), qt.Equals, "ready")
	c.Assert(loadedState(manager.ContextStatus{State: "degraded"}), qt.Equals, "degraded") // The session has ended.
	c.Assert(loadedState(manager.ContextStatus{State: "loading", Registrations: 1}), qt.Equals, "loading")
}

func TestCanHaveClients(t *testing.T) {
	c := qt.New(t)
	for _, test := range []struct {
		status manager.ContextStatus
		want   bool
	}{
		{manager.ContextStatus{State: "failed"}, false},
		{manager.ContextStatus{State: "failed", Clients: 1}, true},
		{manager.ContextStatus{State: "creating"}, true},
		{manager.ContextStatus{State: "idle"}, true},
	} {
		c.Assert(canHaveClients(test.status), qt.Equals, test.want, qt.Commentf("%+v", test.status))
	}
}

// Another profile can have its own Go command, which only a client may run.
func TestLoadAheadLeavesOtherProfilesAlone(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := aheadFiles(t)
	s, factory := testService(t)
	var asked []string
	run := s.resolver.Run
	s.resolver.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if slices.Contains(environment, "CGO_ENABLED=1") {
			asked = append(asked, arguments[0])
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	config := project.Config{Root: in("app"), Discovery: "none", DefaultProfile: "plain",
		Profiles: map[string]project.Profile{"plain": {CGO: "0"}, "other": {CGO: "1"}}}
	c.Assert(s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	asked = nil
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("app"))), qt.Equals, contract.CodeBackendFailure)
	c.Assert(factory.opens.Load() > 0, qt.IsTrue)
	c.Assert(asked, qt.HasLen, 0)
	_, err := s.Choices(t.Context(), in("app"))
	c.Assert(err, qt.IsNil)
	c.Assert(asked, qt.Not(qt.HasLen), 0)
}

// A registered repository can have a module that nobody has registered. A
// question of a client adds it, but a search in its files does not.
func TestLoadAheadAddsNoNewProject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := enrollFiles(t, map[string]string{
		"all/known/go.mod": "module example.com/known\n\ngo 1.26.11\n",
		"all/other/go.mod": "module example.com/other\n\ngo 1.26.11\n",
	})
	commitWithWorktree(t, in("all"), in("fix"))
	s, factory := testService(t)
	config := project.Config{Root: in("all/known"), Discovery: "none"}
	c.Assert(s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &config}).Error, qt.IsNil)
	roots := func() (roots []string) {
		projects, err := s.registry.List(t.Context())
		c.Assert(err, qt.IsNil)
		for _, p := range projects {
			roots = append(roots, p.Root)
		}
		slices.Sort(roots)
		return roots
	}
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("fix/other"))), qt.Equals, contract.CodeUnknownContext)
	c.Assert(roots(), qt.DeepEquals, []string{in("all/known")})
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	c.Assert(codeOf(s.LoadAhead(t.Context(), in("fix/known"))), qt.Equals, contract.CodeBackendFailure)
	c.Assert(roots(), qt.DeepEquals, []string{in("all/known"), in("fix/known")})
	_, err := s.Choices(t.Context(), in("fix/other"))
	c.Assert(err, qt.IsNil)
	c.Assert(roots(), qt.DeepEquals, []string{in("all/known"), in("fix/known"), in("fix/other")})
}

func TestLoadAheadPause(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var loads loadsAhead
	now := time.Unix(1000, 0)
	begin := func(directory string) (func(), bool) {
		_, done, ok := loads.begin(t.Context(), directory, 2, now)
		return done, ok
	}
	first, ok := begin("a")
	c.Assert(ok, qt.IsTrue)
	second, ok := begin("b")
	c.Assert(ok, qt.IsTrue)
	_, ok = begin("c")
	c.Assert(ok, qt.IsFalse)
	second()
	third, ok := begin("c")
	c.Assert(ok, qt.IsTrue)
	third()
	_, ok = begin("c")
	c.Assert(ok, qt.IsFalse)
	now = now.Add(loadAheadPause)
	_, ok = begin("a")
	c.Assert(ok, qt.IsFalse) // It is still loading.
	first()
	again, ok := begin("a")
	c.Assert(ok, qt.IsTrue)
	again()
	c.Assert(loads.asked, qt.HasLen, 1)
	c.Assert(loads.running, qt.HasLen, 0)
}

// The hook of an agent sends the request before each command that searches.
func TestLoadRequestDoesNotWait(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := aheadFiles(t)
	factory := newSlowFactory()
	s := testServiceOf(t, t.TempDir(), factory, func(*Config) {})
	addProjects(t, s, in("app"))
	listener := &controlledListener{connections: make(chan net.Conn, 1), done: make(chan struct{})}
	server, client := net.Pipe()
	listener.connections <- server
	t.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- s.serveConnections(ctx, listener) }()

	c.Assert(client.SetDeadline(time.Now().Add(30*time.Second)), qt.IsNil)
	request, err := json.Marshal(Request{Version: ProtocolVersion, Operation: "project.load", Selection: bridge.Selection{Root: in("app")}})
	c.Assert(err, qt.IsNil)
	_, err = client.Write(append(request, '\n'))
	c.Assert(err, qt.IsNil)
	reader := bufio.NewReader(client)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var response Response
	c.Assert(json.Unmarshal(line, &response), qt.IsNil)
	c.Assert(response.Error, qt.IsNil)
	_, err = reader.ReadByte()
	c.Assert(err, qt.ErrorIs, io.EOF)

	// The load goes on without the connection, but does not hold up the end of
	// the service.
	<-factory.started
	cancel()
	select {
	case err := <-served:
		c.Assert(err, qt.IsNil)
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not end")
	}
}
