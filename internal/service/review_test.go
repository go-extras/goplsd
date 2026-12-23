package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

func TestNewRejectsNilFactory(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, err := New(Config{RuntimeDir: t.TempDir(), ConfigDir: t.TempDir(), BackendIdentity: "qualified"}, nil)
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}

func TestResolutionHoldIsIncarnationSpecific(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	resolved := workspace.Context{ID: "recreated"}
	oldRelease, err := s.holdResolution(resolved)
	c.Assert(err, qt.IsNil)
	delete(s.contexts, resolved.ID)
	newRelease, err := s.holdResolution(resolved)
	c.Assert(err, qt.IsNil)
	oldRelease()
	oldRelease()
	c.Assert(s.contexts[resolved.ID].Pins, qt.Equals, 1)
	newRelease()
	newRelease()
	c.Assert(s.contexts[resolved.ID].Pins, qt.Equals, 0)
}

func TestOldResolutionCannotRetireCurrentContext(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	root := t.TempDir()
	module := filepath.Join(root, "go.mod")
	c.Assert(os.WriteFile(module, []byte("module example.com/old\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	_, err := s.registry.Add(t.Context(), project.Config{Root: root, Discovery: "none"})
	c.Assert(err, qt.IsNil)
	old, err := s.resolve(t.Context(), bridge.Selection{Root: root})
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(module, []byte("module example.com/current\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	current, err := s.resolve(t.Context(), bridge.Selection{Root: root})
	c.Assert(err, qt.IsNil)
	c.Assert(current.ID, qt.Not(qt.Equals), old.ID)
	spec, err := contextSpec(*current)
	c.Assert(err, qt.IsNil)
	_, err = s.manager.Acquire(t.Context(), spec, "client", 0)
	c.Assert(err, qt.IsNotNil)
	err = s.retireSuperseded(t.Context(), *old, nil)
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	c.Assert(s.manager.Status().Contexts, qt.HasLen, 1)
	c.Assert(s.manager.Status().Contexts[0].ContextID, qt.Equals, current.ID)
	c.Assert(s.contexts[current.ID].Context.ID, qt.Equals, current.ID)
}

func TestScopeGateCancellationAndIndependence(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	first, err := s.lockScope(t.Context(), "project-a")
	c.Assert(err, qt.IsNil)
	second, err := s.lockScope(t.Context(), "project-b")
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.lockScope(ctx, "project-a")
	c.Assert(err, qt.ErrorIs, context.Canceled)
	first()
	first()
	second()
	c.Assert(s.scopeGates, qt.HasLen, 0)
}

type failedListener struct {
	conn net.Conn
	err  error
}

func (l *failedListener) Accept() (net.Conn, error) {
	if l.conn != nil {
		conn := l.conn
		l.conn = nil
		return conn, nil
	}
	return nil, l.err
}
func (*failedListener) Close() error   { return nil }
func (*failedListener) Addr() net.Addr { return nil }

func TestAcceptFailureJoinsConnections(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	want := errors.New("injected accept failure")
	done := make(chan error, 1)
	go func() { done <- s.serveConnections(t.Context(), &failedListener{conn: left, err: want}) }()
	select {
	case err := <-done:
		c.Assert(err, qt.ErrorIs, want)
	case <-time.After(time.Second):
		t.Fatal("accept failure left a management worker blocked")
	}
	c.Assert(s.connections, qt.HasLen, 0)
	_, err := right.Read(make([]byte, 1))
	c.Assert(err, qt.ErrorIs, io.EOF)
}

func TestManagementResponseIncludesNewlineInLimit(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		size     int
		rejected bool
	}{{"largest accepted frame", (4 << 20) - 1, false}, {"newline exceeds limit", 4 << 20, true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			s, _ := testService(t)
			base, err := json.Marshal(Response{Version: 1, Result: ""})
			c.Assert(err, qt.IsNil)
			response := Response{Version: 1, Result: strings.Repeat("x", test.size-len(base))}
			left, right := net.Pipe()
			t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
			done := make(chan bool, 1)
			go func() { done <- s.respond(left, response) }()
			line, err := bufio.NewReaderSize(right, (4<<20)+1).ReadSlice('\n')
			c.Assert(err, qt.IsNil)
			c.Assert(<-done, qt.IsTrue)
			c.Assert(len(line) <= 4<<20, qt.IsTrue)
			var actual Response
			c.Assert(json.Unmarshal(line, &actual), qt.IsNil)
			c.Assert(actual.Error != nil, qt.Equals, test.rejected)
		})
	}
}

type closeErrorFactory struct{}

func (*closeErrorFactory) Open(_ context.Context, spec manager.Spec, generation uint64, _ *watch.Set) (manager.Session, error) {
	return &closeErrorSession{identity: contract.Identity{ContextID: spec.ContextID, Generation: generation, BackendEpoch: 1}, done: make(chan struct{})}, nil
}

type closeErrorSession struct {
	identity contract.Identity
	done     chan struct{}
	once     sync.Once
}

func (s *closeErrorSession) Identity() contract.Identity { return s.identity }
func (*closeErrorSession) Connect(context.Context) (manager.Client, error) {
	return &closeErrorClient{}, nil
}
func (*closeErrorSession) NotifyChanges(context.Context, []watch.Event) error { return nil }
func (*closeErrorSession) Barrier(context.Context) error                      { return nil }
func (s *closeErrorSession) Done() <-chan struct{}                            { return s.done }
func (*closeErrorSession) Err() error                                         { return nil }
func (s *closeErrorSession) Close(context.Context) error {
	s.once.Do(func() { close(s.done) })
	return errors.New("private cleanup cause TOKEN=SECRET")
}

type closeErrorClient struct{}

func (*closeErrorClient) InitializeResult() *mcp.InitializeResult {
	return &mcp.InitializeResult{ProtocolVersion: "2025-11-25"}
}
func (*closeErrorClient) ListTools(context.Context, *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	return &mcp.ListToolsResult{}, nil
}
func (*closeErrorClient) CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{}, nil
}
func (*closeErrorClient) Close() error { return nil }

func TestCommittedMutationSurvivesDrainFailure(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"project.update", "project.remove"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			base := t.TempDir()
			s, err := New(Config{RuntimeDir: filepath.Join(base, "run"), ConfigDir: filepath.Join(base, "config"), Go: testGo(t), BackendIdentity: "qualified-test", Limits: manager.DefaultOptions()}, &closeErrorFactory{})
			c.Assert(err, qt.IsNil)
			t.Cleanup(func() { c.Check(s.Close(context.Background()), qt.IsNil) })
			root := t.TempDir()
			p, err := s.registry.Add(t.Context(), project.Config{Root: root, Discovery: "none"})
			c.Assert(err, qt.IsNil)
			lease, err := s.manager.Acquire(t.Context(), manager.Spec{Key: "context", ContextID: "context", ProjectID: p.ID, Root: root, ShardKey: "shard"}, "client", 0)
			c.Assert(err, qt.IsNil)
			t.Cleanup(func() { c.Check(lease.Release(), qt.IsNil) })
			response := s.Control(t.Context(), Request{Version: 1, Operation: operation, ID: p.ID, Revision: p.Revision, Config: &project.Config{Root: root, Name: "updated", Discovery: "none"}})
			c.Assert(response.Error, qt.IsNotNil)
			outcome, ok := response.Result.(Detachment)
			c.Assert(ok, qt.IsTrue)
			c.Assert(outcome.Committed, qt.IsTrue)
			c.Assert(outcome.Durability, qt.Equals, "confirmed")
			c.Assert(outcome.Action, qt.Equals, "retiring")
			c.Assert(outcome.AffectedLeases, qt.Equals, 1)
			c.Assert(outcome.DetachedLeases, qt.Equals, 0)
			c.Assert(outcome.DrainError, qt.IsNotNil)
			current, getErr := s.registry.Get(t.Context(), p.ID)
			if operation == "project.update" {
				c.Assert(getErr, qt.IsNil)
				c.Assert(current.Revision, qt.Equals, p.Revision+1)
				c.Assert(outcome.Project.Revision, qt.Equals, current.Revision)
			} else {
				c.Assert(getErr, qt.IsNotNil)
			}
			data, err := json.Marshal(response)
			c.Assert(err, qt.IsNil)
			c.Assert(string(data), qt.Not(qt.Contains), "SECRET")
		})
	}
}

// gopls needs a filter for each nested checkout. The inventory has them as
// excluded roots, and a filter for one path would cost it the fast proofs.
func TestContextSpecKeepsCheckoutFiltersOutOfTheInventory(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := t.TempDir()
	filters := json.RawMessage(`["-**/node_modules","-generated","-.worktrees/feature","-work*"]`)
	spec, err := contextSpec(workspace.Context{ID: "nested", Root: root,
		ExcludedRoots: []string{filepath.Join(root, ".worktrees", "feature"), filepath.Join(root, "work*")},
		Profile:       workspace.ResolvedProfile{Settings: map[string]json.RawMessage{"directoryFilters": filters}}})
	c.Assert(err, qt.IsNil)
	c.Assert(spec.Filters, qt.DeepEquals, []string{"-**/node_modules", "-generated", "-work*"})
	c.Assert(spec.ExcludedRoots, qt.HasLen, 2)
	c.Assert(spec.Configuration["directoryFilters"], qt.DeepEquals, []any{"-**/node_modules", "-generated", "-.worktrees/feature", "-work*"})
}
