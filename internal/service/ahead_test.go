package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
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
	gitRun(t, t.Context(), in("app"), "init", "-q")
	gitRun(t, t.Context(), in("app"), "add", ".")
	gitRun(t, t.Context(), in("app"), "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	gitRun(t, t.Context(), in("app"), "worktree", "add", "-q", "--detach", in("app-fix"))
	return in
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

	// A shutdown does not wait for a load that no client needs.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resume, err := s.pauseAdmission(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(<-factory.stopped, qt.ErrorIs, context.Canceled)
	c.Assert(<-loaded, qt.IsNotNil)
	resume()

	// It was not a refusal for the time after that.
	go func() { loaded <- s.LoadAhead(t.Context(), in("other")) }()
	<-factory.started
	s.ahead.cancel()
	c.Assert(<-loaded, qt.IsNotNil)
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

	// The load goes on without the connection, but not without the service.
	<-factory.started
	cancel()
	c.Assert(<-factory.stopped, qt.ErrorIs, context.Canceled)
	select {
	case err := <-served:
		c.Assert(err, qt.IsNil)
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not end")
	}
}
