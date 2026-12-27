package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type fakeFactory struct {
	mu                                                   sync.Mutex
	opens, closes, connects, clientCloses, calls, drains int
	epoch                                                uint64
	sessions                                             []*fakeSession
	onOpen                                               func(context.Context) error
	onClose                                              func(context.Context, *fakeSession) error
	onBarrier                                            func(context.Context, *fakeSession) error
	onCall                                               func(context.Context, *fakeSession, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	onList                                               func(*fakeSession)
	register                                             bool
}

type fakeStats struct {
	opens, closes, connects, clientCloses, calls, drains int
	sessions                                             []*fakeSession
}

func (f *fakeFactory) snapshot() fakeStats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeStats{f.opens, f.closes, f.connects, f.clientCloses, f.calls, f.drains, append([]*fakeSession(nil), f.sessions...)}
}

type fakeSession struct {
	factory       *fakeFactory
	identity      contract.Identity
	done          chan struct{}
	once          sync.Once
	loaded        string
	subscriptions *watch.Set
}
type fakeClient struct {
	session *fakeSession
	once    sync.Once
}

func (f *fakeFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	f.mu.Lock()
	f.opens++
	onOpen := f.onOpen
	epoch := f.epoch
	if epoch == 0 {
		epoch = 1
		f.epoch = 1
	}
	f.mu.Unlock()
	if onOpen != nil {
		if err := onOpen(ctx); err != nil {
			return nil, err
		}
	}
	if f.register {
		if err := subscriptions.Register("go", json.RawMessage(`{"watchers":[{"globPattern":"**/*.go"}]}`)); err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile(filepath.Join(spec.Root, "data.txt"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s := &fakeSession{factory: f, identity: contract.Identity{ContextID: spec.ContextID, BackendEpoch: epoch, Generation: generation}, done: make(chan struct{}), loaded: string(data), subscriptions: subscriptions}
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	return s, nil
}
func (f *fakeFactory) DrainShard(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drains++
	f.epoch++
	return nil
}
func (s *fakeSession) Identity() contract.Identity { return s.identity }
func (s *fakeSession) Connect(context.Context) (Client, error) {
	s.factory.mu.Lock()
	s.factory.connects++
	s.factory.mu.Unlock()
	return &fakeClient{session: s}, nil
}
func (s *fakeSession) NotifyChanges(context.Context, []watch.Event) error { return nil }
func (s *fakeSession) Barrier(ctx context.Context) error {
	s.factory.mu.Lock()
	onBarrier := s.factory.onBarrier
	s.factory.mu.Unlock()
	if onBarrier != nil {
		return onBarrier(ctx, s)
	}
	return nil
}
func (s *fakeSession) Done() <-chan struct{} { return s.done }
func (s *fakeSession) Err() error            { return errors.New("fixture session ended") }
func (s *fakeSession) Close(ctx context.Context) error {
	s.factory.mu.Lock()
	onClose := s.factory.onClose
	s.factory.mu.Unlock()
	if onClose != nil {
		return onClose(ctx, s)
	}
	s.completeClose()
	return nil
}

func (s *fakeSession) completeClose() {
	s.once.Do(func() { close(s.done); s.factory.mu.Lock(); s.factory.closes++; s.factory.mu.Unlock() })
}
func (s *fakeSession) crash() {
	s.factory.mu.Lock()
	s.factory.epoch++
	s.factory.mu.Unlock()
	if err := s.Close(context.Background()); err != nil {
		panic(err)
	}
}
func (c *fakeClient) InitializeResult() *mcp.InitializeResult {
	return &mcp.InitializeResult{ProtocolVersion: "2025-11-25"}
}
func (c *fakeClient) ListTools(context.Context, *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	if onList := c.session.factory.onList; onList != nil {
		onList(c.session)
	}
	return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: "go_search"}}}, nil
}
func (c *fakeClient) CallTool(ctx context.Context, p *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	f := c.session.factory
	f.mu.Lock()
	f.calls++
	fn := f.onCall
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, c.session, p)
	}
	return nativeResult(c.session.loaded), nil
}
func (c *fakeClient) Close() error {
	c.once.Do(func() { c.session.factory.mu.Lock(); c.session.factory.clientCloses++; c.session.factory.mu.Unlock() })
	return nil
}
func nativeResult(value string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: value}}}
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	text, ok := result.Content[0].(*mcp.TextContent)
	qt.New(t).Assert(ok, qt.IsTrue)
	return text.Text
}
func code(t *testing.T, err error, want contract.Code) {
	t.Helper()
	failure, ok := errors.AsType[*contract.Error](err)
	c := qt.New(t)
	c.Assert(ok, qt.IsTrue, qt.Commentf("error=%v", err))
	c.Assert(failure.Data().Code, qt.Equals, want)
}
func fixture(t *testing.T, key string) Spec {
	t.Helper()
	root := t.TempDir()
	qt.New(t).Assert(os.WriteFile(filepath.Join(root, "data.txt"), []byte("initial"), 0o600), qt.IsNil)
	return Spec{Key: key, ContextID: key, ProjectID: "project", Root: root, ProfileKey: "profile", ShardKey: "shard"}
}

// unwatchedFixture is a fixture without kernel events, for tests that wait for
// all goroutines of a synctest bubble. The reader of the events never blocks
// durably. goplsd does not watch a root behind a link.
func unwatchedFixture(t *testing.T, key string) Spec {
	t.Helper()
	spec := fixture(t, key)
	if runtime.GOOS == "linux" {
		link := filepath.Join(t.TempDir(), "link")
		qt.New(t).Assert(os.Symlink(spec.Root, link), qt.IsNil)
		spec.Root = link
	}
	return spec
}

func newTestManager(t *testing.T, f Factory, change func(*Options)) *Manager {
	t.Helper()
	o := DefaultOptions()
	o.PollInterval = time.Hour
	o.RequestTimeout = 5 * time.Second
	o.InitializationTimeout = 5 * time.Second
	o.CloseTimeout = time.Second
	o.RecoveryBackoff = time.Nanosecond
	if change != nil {
		change(&o)
	}
	m, err := New(f, o)
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		qt.New(t).Assert(m.Close(ctx), qt.IsNil)
	})
	return m
}
func acquire(t *testing.T, m *Manager, s Spec, id string) *Lease {
	t.Helper()
	l, err := m.Acquire(t.Context(), s, id, 0)
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(func() { qt.New(t).Assert(l.Release(), qt.IsNil) })
	return l
}

func nativeInventorySnapshot(m *Manager, lease *Lease) watch.Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return lease.entry.inventory
}

func replaceNativeInventory(t *testing.T, lease *Lease, observe func(context.Context) (watch.Snapshot, error)) {
	t.Helper()
	if lease.entry.nativeInventory == nil {
		t.Fatal("native context has no retained inventory observation")
	}
	lease.entry.nativeInventory.Close()
	lease.entry.nativeInventory = watch.NewObservation(observe)
}

func freezeNativeInventory(t *testing.T, m *Manager, lease *Lease) {
	t.Helper()
	snapshot := nativeInventorySnapshot(m, lease)
	replaceNativeInventory(t, lease, func(context.Context) (watch.Snapshot, error) {
		return snapshot, nil
	})
}

func TestAcquireInitializationUsesInitializationBudget(t *testing.T) {
	c := qt.New(t)
	allow := make(chan struct{})
	initializationStarted := make(chan struct{})
	f := &fakeFactory{onOpen: func(ctx context.Context) error {
		close(initializationStarted)
		select {
		case <-allow:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	requestTimeout := 20 * time.Millisecond
	m := newTestManager(t, f, func(options *Options) {
		options.RequestTimeout = requestTimeout
		options.InitializationTimeout = time.Second
	})
	spec := fixture(t, "initialization-budget")

	leaseResult := make(chan *Lease, 1)
	errorResult := make(chan error, 1)
	go func() {
		lease, acquireErr := m.AcquireInitialization(t.Context(), spec, "initialize", 0)
		leaseResult <- lease
		errorResult <- acquireErr
	}()
	select {
	case <-initializationStarted:
	case <-time.After(time.Second):
		t.Fatal("initialization acquire did not enter the factory")
	}
	timer := time.NewTimer(3 * requestTimeout)
	defer timer.Stop()
	<-timer.C
	close(allow)
	lease := <-leaseResult
	c.Assert(<-errorResult, qt.IsNil)
	c.Assert(lease, qt.IsNotNil)
	c.Assert(lease.Release(), qt.IsNil)
}
func search(t *testing.T, l *Lease) (*mcp.CallToolResult, Metadata, error) {
	t.Helper()
	return l.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "x"}}, 0)
}

func TestConcurrentAcquireDeduplicatesAndCancellationIsLocal(t *testing.T) {
	c := qt.New(t)
	opened, allow := make(chan struct{}), make(chan struct{})
	f := &fakeFactory{}
	f.onOpen = func(ctx context.Context) error {
		close(opened)
		select {
		case <-allow:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	first, cancel := context.WithCancel(t.Context())
	firstResult := make(chan error, 1)
	go func() {
		l, err := m.Acquire(first, spec, "first", 1)
		if l != nil {
			err = errors.Join(err, l.Release())
		}
		firstResult <- err
	}()
	<-opened
	secondResult := make(chan *Lease, 1)
	secondError := make(chan error, 1)
	go func() { l, err := m.Acquire(t.Context(), spec, "second", 1); secondResult <- l; secondError <- err }()
	cancel()
	code(t, <-firstResult, contract.CodeCancelled)
	close(allow)
	l := <-secondResult
	c.Assert(<-secondError, qt.IsNil)
	c.Assert(l, qt.IsNotNil)
	defer func() { c.Assert(l.Release(), qt.IsNil) }()
	_, metadata, err := l.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(m.Status().Contexts[0].Clients, qt.Equals, 1)
	c.Assert(m.Status().Contexts[0].ProjectID, qt.Equals, spec.ProjectID)
	c.Assert(m.Status().Contexts[0].ShardKey, qt.Equals, spec.ShardKey)
}

func TestDistinctClientsRetainOneKeeperAndCancelIndependently(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	a, b := acquire(t, m, spec, "a"), acquire(t, m, spec, "b")
	_, _, err := a.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	_, _, err = b.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(f.snapshot().connects, qt.Equals, 2)
	started := make(chan struct{})
	var count atomic.Int32
	f.mu.Lock()
	f.onCall = func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		if count.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nativeResult(s.loaded), nil
	}
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { _, _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0); first <- err }()
	<-started
	go func() { _, _, err := search(t, b); second <- err }()
	cancel()
	code(t, <-first, contract.CodeCancelled)
	c.Assert(<-second, qt.IsNil)
	c.Assert(a.Release(), qt.IsNil)
	c.Assert(b.Release(), qt.IsNil)
	c.Assert(f.snapshot().closes, qt.Equals, 0)
	c.Assert(f.snapshot().clientCloses, qt.Equals, 2)
	reconnected := acquire(t, m, spec, "later")
	_, _, err = reconnected.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(f.snapshot().connects, qt.Equals, 3)
}

func TestIndexedReadRetriesOnlyOnceWhenBothObservationsChange(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed")
	spec.Indexed = true
	writes := 0
	f := &fakeFactory{onCall: func(_ context.Context, session *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		writes++
		// #nosec G703 -- This path is fixed within the test-owned temporary workspace.
		if err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), fmt.Appendf(nil, "saved %d", writes), 0o600); err != nil {
			return nil, err
		}
		return nativeResult(session.loaded), nil
	}}
	m := newTestManager(t, f, nil)
	lease := acquire(t, m, spec, "reader")
	result, _, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(result, qt.IsNil)
	code(t, err, contract.CodeNotReady)
	c.Assert(f.snapshot().calls, qt.Equals, 2)
	c.Assert(f.snapshot().opens, qt.Equals, 2)
	c.Assert(lease.Metadata().Fresh, qt.IsFalse)
}

func TestFreshnessReconstructsAndReconnectsIdleLeases(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{register: true}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	a, b := acquire(t, m, spec, "a"), acquire(t, m, spec, "b")
	_, before, err := a.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	_, _, err = b.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600), qt.IsNil)
	result, after, err := search(t, a)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(after.Sequence > before.Sequence, qt.IsTrue)
	c.Assert(resultText(t, result), qt.Equals, "updated")
	_, other, err := search(t, b)
	c.Assert(err, qt.IsNil)
	c.Assert(other.Identity, qt.Equals, after.Identity)
	c.Assert(f.snapshot().opens, qt.Equals, 2)
	c.Assert(f.snapshot().connects, qt.Equals, 4)
	old := f.snapshot().sessions[0]
	registrations, _, _ := old.subscriptions.Status()
	c.Assert(registrations, qt.Equals, 0)
	c.Assert(m.Status().Contexts[0].Registrations, qt.Equals, 1)
	_, _, err = a.ListTools(t.Context(), &mcp.ListToolsParams{}, after.Sequence+1)
	code(t, err, contract.CodeNotReady)
}

func TestOnlyReadOnlyCallRetriesPublishedSuccessor(t *testing.T) {
	for _, test := range []struct {
		name      string
		tool      string
		wantCalls int64
		wantRetry bool
	}{
		{name: "read only", tool: "go_search", wantCalls: 2, wantRetry: true},
		{name: "proposal", tool: "go_diagnostics", wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			var calls atomic.Int64
			spec := fixture(t, "successor-retry")
			var m *Manager
			var publish sync.Once
			var publishErr error
			f := &fakeFactory{onCall: func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				calls.Add(1)
				publish.Do(func() {
					publishErr = os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600)
					if publishErr == nil {
						m.mu.Lock()
						entry := m.entries[spec.Key]
						m.mu.Unlock()
						publishErr = m.refresh(ctx, entry)
					}
				})
				return nativeResult(s.loaded), nil
			}}
			m = newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "reader")
			result, metadata, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool}, 0)
			c.Assert(publishErr, qt.IsNil)
			if test.wantRetry {
				c.Assert(err, qt.IsNil)
				c.Assert(resultText(t, result), qt.Equals, "updated")
				c.Assert(metadata.Identity, qt.Equals, lease.Metadata().Identity)
			} else {
				c.Assert(result, qt.IsNil)
				code(t, err, contract.CodeStaleGeneration)
			}
			c.Assert(calls.Load(), qt.Equals, test.wantCalls)
		})
	}
}

func TestNativeReadObservesSaveBeforeSuccessorIsPublished(t *testing.T) {
	for _, test := range []struct {
		name                              string
		tool                              string
		config, declaration, backendError bool
		want                              contract.Code
	}{
		{name: "read only", tool: "go_search"},
		{name: "proposal", tool: "go_diagnostics", want: contract.CodeNotReady},
		{name: "changed configuration", tool: "go_search", config: true, want: contract.CodeNotReady},
		{name: "changed declaration", tool: "go_search", config: true, declaration: true, want: contract.CodeStaleGeneration},
		{name: "backend error", tool: "go_search", backendError: true, want: contract.CodeNotReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "save-during-read")
			path := filepath.Join(spec.Root, "data.txt")
			if test.config {
				spec.ConfigurationFiles = []string{path}
			}
			if test.declaration {
				spec.DeclarationFiles = []string{path}
			}
			var firstDeadline time.Time
			f := &fakeFactory{onCall: func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				deadline, ok := ctx.Deadline()
				if !ok {
					return nil, errors.New("missing request deadline")
				}
				if firstDeadline.IsZero() {
					firstDeadline = deadline
					if err := os.WriteFile(path, []byte("updated"), 0o600); err != nil {
						return nil, err
					}
					if test.backendError {
						return nil, errors.New("call failed during save")
					}
				} else if !deadline.Equal(firstDeadline) {
					return nil, errors.New("retry received another request budget")
				}
				return nativeResult(s.loaded), nil
			}}
			m := newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "reader")
			before := lease.Metadata()
			result, meta, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: test.tool}, 0)
			if test.want != "" {
				c.Assert(result, qt.IsNil)
				code(t, err, test.want)
				c.Assert(f.snapshot().calls, qt.Equals, 1)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(resultText(t, result), qt.Equals, "updated")
			c.Assert(meta.Sequence > before.Sequence, qt.IsTrue)
			c.Assert(meta.Identity, qt.Equals, lease.Metadata().Identity)
			c.Assert(f.snapshot().calls, qt.Equals, 2)
		})
	}
}

func TestDiskWriteDuringNativeResultRejectsStaleResponse(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	l := acquire(t, m, spec, "client")
	f.onCall = func(_ context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), fmt.Appendf(nil, "concurrent %d", f.snapshot().calls), 0o600)
		return nativeResult(s.loaded), err
	}
	result, _, err := search(t, l)
	code(t, err, contract.CodeNotReady)
	c.Assert(result, qt.IsNil)
	c.Assert(f.snapshot().calls, qt.Equals, maxNativeAttempts)
	c.Assert(m.Status().Contexts[0].Fresh, qt.IsFalse)
	f.mu.Lock()
	f.onCall = nil
	f.mu.Unlock()
	result, metadata, err := search(t, l)
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(resultText(t, result), qt.Equals, "concurrent "+strconv.Itoa(maxNativeAttempts))
	c.Assert(m.Status().FreshnessFailures > 0, qt.IsTrue)
}

func TestCrashNeverReplaysDispatchedOperationAndChangesEpoch(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	l := acquire(t, m, spec, "client")
	before := l.Metadata()
	f.onCall = func(_ context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		s.crash()
		return nativeResult("late old response"), nil
	}
	result, _, err := search(t, l)
	code(t, err, contract.CodeBackendFailure)
	c.Assert(result, qt.IsNil)
	f.mu.Lock()
	f.onCall = nil
	f.mu.Unlock()
	c.Assert(f.snapshot().calls, qt.Equals, 1)
	_, after, err := search(t, l)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Identity.BackendEpoch > before.Identity.BackendEpoch, qt.IsTrue)
	c.Assert(after.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(f.snapshot().calls, qt.Equals, 2)
	c.Assert(m.Status().Restarts > 0, qt.IsTrue)
}

func TestIdleLRUCapacityAndTTLWithClock(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	a, b, d := fixture(t, "a"), fixture(t, "b"), fixture(t, "d")
	m := newTestManager(t, f, func(o *Options) { o.MaxContexts = 2; o.MaxInitializations = 2; o.IdleTTL = time.Minute })
	clock := time.Unix(1000, 0)
	m.now = func() time.Time { return clock }
	la, lb := acquire(t, m, a, "a"), acquire(t, m, b, "b")
	_, err := m.Acquire(t.Context(), d, "blocked", 0)
	code(t, err, contract.CodeOverloaded)
	c.Assert(la.Release(), qt.IsNil)
	c.Assert(lb.Release(), qt.IsNil)
	ld := acquire(t, m, d, "d")
	status := m.Status()
	c.Assert(status.Contexts, qt.HasLen, 2)
	c.Assert(status.Contexts[0].ContextID, qt.Equals, "b")
	c.Assert(status.LastEviction, qt.Equals, "capacity")
	c.Assert(ld.Release(), qt.IsNil)
	generation, idle := m.IdleGeneration()
	c.Assert(idle, qt.IsFalse)
	c.Assert(generation, qt.Equals, uint64(3))
	last, quiet := m.LastUse()
	c.Assert(quiet, qt.IsTrue)
	c.Assert(last, qt.Equals, clock)
	clock = clock.Add(time.Minute)
	m.sweep()
	for _, lease := range []*Lease{lb, ld} {
		c.Assert(m.closeEntry(t.Context(), lease.entry), qt.IsNil)
	}
	status = m.Status()
	c.Assert(status.Contexts, qt.HasLen, 0)
	c.Assert(status.LastEviction, qt.Equals, "idle_ttl")
	c.Assert(f.snapshot().opens, qt.Equals, 3)
	c.Assert(f.snapshot().closes, qt.Equals, 3)
	c.Assert(f.snapshot().drains, qt.Equals, 1)
	_, quiet = m.LastUse()
	c.Assert(quiet, qt.IsFalse)
	after, idle := m.IdleGeneration()
	c.Assert(idle, qt.IsTrue)
	c.Assert(after, qt.Equals, generation)
}

// The projects that clients asked last stay open longer, except for a guess and
// while the heap is large.
func TestRecentContextsStayOpenLonger(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	m := newTestManager(t, f, func(o *Options) {
		o.IdleTTL, o.RecentTTL = 5*time.Minute, 30*time.Minute
		o.RecentContexts, o.RecentHeapBytes, o.MaxContexts = 2, 100, 8
	})
	clock, heap := time.Unix(1000, 0), int64(100)
	m.mu.Lock()
	m.now, m.liveHeap = func() time.Time { return clock }, func() int64 { return heap }
	m.mu.Unlock()
	roots := make(map[string]string)
	use := func(names ...string) {
		for _, name := range names {
			spec := fixture(t, name)
			if root := roots[name]; root != "" {
				spec.Root = root
			}
			roots[name] = spec.Root
			clock = clock.Add(time.Second)
			c.Assert(acquire(t, m, spec, name).Release(), qt.IsNil)
		}
	}
	after := func(pause time.Duration) string {
		m.mu.Lock()
		clock = clock.Add(pause)
		m.mu.Unlock()
		m.sweep()
		// A project that is closing still takes one of the places.
		for m.Status().Closing != 0 {
			time.Sleep(time.Millisecond)
		}
		var open []string
		m.mu.Lock()
		defer m.mu.Unlock()
		for key := range m.entries {
			open = append(open, key)
		}
		slices.Sort(open)
		return strings.Join(open, " ")
	}
	use("a", "b", "c")
	guess := fixture(t, "guess")
	clock = clock.Add(time.Second)
	lease, err := m.AcquireAhead(t.Context(), guess, "ahead", 1)
	c.Assert(err, qt.IsNil)
	c.Assert(lease.Release(), qt.IsNil)
	c.Assert(after(4*time.Minute), qt.Equals, "a b c guess")
	c.Assert(after(2*time.Minute), qt.Equals, "b c")
	c.Assert(after(15*time.Minute), qt.Equals, "b c")
	use("a")
	c.Assert(after(6*time.Minute), qt.Equals, "a c")
	c.Assert(after(20*time.Minute), qt.Equals, "a")
	c.Assert(after(5*time.Minute), qt.Equals, "")

	use("a", "b")
	c.Assert(after(6*time.Minute), qt.Equals, "a b")

	// A load ahead of a question does not take the place of a project in use.
	use("c", "d")
	clock = clock.Add(time.Second)
	spec := fixture(t, "b")
	spec.Root = roots["b"]
	lease, err = m.AcquireAhead(t.Context(), spec, "ahead", 1)
	c.Assert(err, qt.IsNil)
	c.Assert(lease.Release(), qt.IsNil)
	c.Assert(after(4*time.Minute), qt.Equals, "b c d")
	c.Assert(after(2*time.Minute), qt.Equals, "c d")

	// A project that a client still holds is one of the recent ones.
	clock = clock.Add(time.Second)
	held := acquire(t, m, fixture(t, "held"), "held")
	c.Assert(after(6*time.Minute), qt.Equals, "d held")
	c.Assert(held.Release(), qt.IsNil)
	c.Assert(after(5*time.Minute), qt.Equals, "d held")

	heap = 101
	c.Assert(after(time.Second), qt.Equals, "")
	use("b")
	c.Assert(after(4*time.Minute), qt.Equals, "b")
	c.Assert(after(time.Minute), qt.Equals, "")
}

// Nobody sees what a background check of an unused project finds.
func TestUnusedContextsAreNotScanned(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	m := newTestManager(t, f, func(o *Options) {
		o.IdleTTL, o.RecentTTL, o.RecentContexts = 5*time.Minute, time.Hour, 1
	})
	now := time.Now()
	m.mu.Lock()
	m.now = func() time.Time { return now }
	m.mu.Unlock()
	spec := fixture(t, "unused")
	c.Assert(acquire(t, m, spec, "client").Release(), qt.IsNil)
	fresh := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.entries[spec.Key].fresh
	}
	pass := func(pause time.Duration) {
		m.mu.Lock()
		now = now.Add(pause)
		m.mu.Unlock()
		m.sweep()
	}
	pass(10 * time.Minute)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	pass(time.Minute)
	c.Assert(fresh(), qt.IsTrue)
	lease := acquire(t, m, spec, "client")
	answer, latest, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(latest.Fresh, qt.IsTrue)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(lease.Release(), qt.IsNil)
	// Soon after a request, a change is still noticed ahead of the next one.
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("again"), 0o600), qt.IsNil)
	pass(time.Minute)
	c.Assert(fresh(), qt.IsFalse)
}

func TestAdmissionRoundRobinBytesAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, &fakeFactory{}, func(o *Options) {
			o.MaxConcurrent = 1
			o.MaxPending = 5
			o.MaxPendingPerClient = 3
			o.MaxQueuedBytes = 100
		})
		owner, err := m.admit(t.Context(), "owner", 10)
		c.Assert(err, qt.IsNil)
		type admitted struct {
			id  string
			p   *permit
			err error
		}
		results := make(chan admitted, 4)
		queue := func(id string) {
			go func() { p, err := m.admit(t.Context(), id, 10); results <- admitted{id, p, err} }()
			synctest.Wait()
		}
		queue("a")
		queue("a")
		queue("b")
		_, err = m.admit(t.Context(), "oversized", 101)
		code(t, err, contract.CodeOverloaded)
		ctx, cancel := context.WithCancel(t.Context())
		go func() { p, err := m.admit(ctx, "cancel", 1); results <- admitted{"cancel", p, err} }()
		synctest.Wait()
		cancel()
		cancelled := <-results
		c.Assert(cancelled.id, qt.Equals, "cancel")
		code(t, cancelled.err, contract.CodeCancelled)
		owner.release()
		for _, id := range []string{"a", "b", "a"} {
			got := <-results
			c.Assert(got.err, qt.IsNil)
			c.Assert(got.id, qt.Equals, id)
			got.p.release()
		}
		status := m.Status()
		c.Assert(status.Pending, qt.Equals, 0)
		c.Assert(status.Active, qt.Equals, 0)
		c.Assert(status.QueuedBytes, qt.Equals, int64(0))
	})
}

func TestRestartBudgetAndFailureDoesNotPoisonOtherShard(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{onOpen: func(context.Context) error {
		return contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil)
	}}
	bad, good := fixture(t, "bad"), fixture(t, "good")
	m := newTestManager(t, f, nil)
	_, err := m.Acquire(t.Context(), bad, "one", 0)
	code(t, err, contract.CodeBackendFailure)
	_, err = m.Acquire(t.Context(), bad, "two", 0)
	code(t, err, contract.CodeBackendFailure)
	f.mu.Lock()
	f.onOpen = nil
	f.mu.Unlock()
	c.Assert(f.snapshot().opens, qt.Equals, 3)
	good.ShardKey = "healthy"
	lease := acquire(t, m, good, "three")
	_, _, err = search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(bad.Root, "data.txt"), []byte("repaired"), 0o600), qt.IsNil)
	repaired := acquire(t, m, bad, "four")
	result, _, err := search(t, repaired)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "repaired")
}

func TestDrainWaitsForDispatchedWorkAndInvalidatesOldLeases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := &fakeFactory{}
		spec := fixture(t, "one")
		m := newTestManager(t, f, nil)
		l := acquire(t, m, spec, "client")
		// This test owns the synctest bubble and proves only dispatch/drain
		// ordering. Keep the production snapshot semantics without starting a
		// long-lived kernel journal reader inside that bubble.
		freezeNativeInventory(t, m, l)
		started, allow := make(chan struct{}), make(chan struct{})
		f.onCall = func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			close(started)
			select {
			case <-allow:
				return nativeResult(s.loaded), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		called := make(chan error, 1)
		go func() { _, _, err := search(t, l); called <- err }()
		<-started
		drained := make(chan error, 1)
		go func() { drained <- m.Drain(t.Context(), spec.ShardKey, "upgrade") }()
		synctest.Wait()
		_, err := m.Acquire(t.Context(), spec, "late", 0)
		code(t, err, contract.CodeOverloaded)
		close(allow)
		c.Assert(<-called, qt.IsNil)
		c.Assert(<-drained, qt.IsNil)
		_, _, err = search(t, l)
		c.Assert(err, qt.IsNotNil)
		f.mu.Lock()
		f.onCall = nil
		f.mu.Unlock()
		c.Assert(f.snapshot().drains, qt.Equals, 1)
		fresh := acquire(t, m, spec, "new")
		_, _, err = search(t, fresh)
		c.Assert(err, qt.IsNil)
	})
}

func TestOneHundredCyclesReleaseOwnedResourcesAndCacheShard(t *testing.T) {
	c := qt.New(t)
	before := runtime.NumGoroutine()
	f := &fakeFactory{}
	spec := fixture(t, "cycle")
	m := newTestManager(t, f, func(o *Options) { o.MaxContexts = 2; o.MaxInitializations = 2; o.MaxSessionsPerShard = 100 })
	for i := range 100 {
		current := spec
		current.Key = fmt.Sprintf("cycle-%d", i)
		current.ContextID = current.Key
		l, err := m.Acquire(t.Context(), current, "client", 0)
		c.Assert(err, qt.IsNil)
		_, _, err = l.InitializeResult(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(l.Release(), qt.IsNil)
		c.Assert(m.Remove(t.Context(), current.Key), qt.IsNil)
		c.Assert(m.Status().Contexts, qt.HasLen, 0)
	}
	m.sweep()
	c.Assert(m.Close(t.Context()), qt.IsNil)
	status := m.Status()
	c.Assert(status.Pending, qt.Equals, 0)
	c.Assert(status.Initializations, qt.Equals, 0)
	c.Assert(f.snapshot().opens, qt.Equals, 100)
	c.Assert(f.snapshot().closes, qt.Equals, 100)
	c.Assert(f.snapshot().connects, qt.Equals, 100)
	c.Assert(f.snapshot().clientCloses, qt.Equals, 100)
	c.Assert(f.snapshot().drains, qt.Equals, 100)
	c.Assert(runtime.NumGoroutine() <= before+2, qt.IsTrue)
}

func TestOldPreservedMtimeAndSizeChangeIsOutsideOwnerContract(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	path := filepath.Join(spec.Root, "data.txt")
	oldTime := time.Now().Add(-time.Hour)
	c.Assert(os.Chtimes(path, oldTime, oldTime), qt.IsNil)
	lease := acquire(t, m, spec, "client")
	baseline := nativeInventorySnapshot(m, lease)
	replaceNativeInventory(t, lease, func(ctx context.Context) (watch.Snapshot, error) {
		return watch.ScanReuse(ctx, lease.entry.watchOptions, baseline)
	})
	before := lease.Metadata()
	c.Assert(os.WriteFile(path, []byte("changed"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(path, oldTime, oldTime), qt.IsNil)
	result, after, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "initial")
	c.Assert(after.Identity.Generation, qt.Equals, before.Identity.Generation)
}

func TestSessionBudgetBoundsLoadsAndRotatesIdleClientLeases(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, func(o *Options) { o.MaxSessionsPerShard = 2 })
	lease := acquire(t, m, spec, "client")
	_, before, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	path := filepath.Join(spec.Root, "data.txt")
	c.Assert(os.WriteFile(path, []byte("second"), 0o600), qt.IsNil)
	_, _, err = search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(path, []byte("third"), 0o600), qt.IsNil)
	_, _, err = search(t, lease)
	code(t, err, contract.CodeResourceExhausted)
	c.Assert(f.snapshot().opens, qt.Equals, 2)
	m.sweep()
	result, after, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "third")
	c.Assert(after.Identity.BackendEpoch > before.Identity.BackendEpoch, qt.IsTrue)
	c.Assert(m.Status().Contexts[0].Clients, qt.Equals, 1)
	c.Assert(f.snapshot().drains, qt.Equals, 1)
	c.Assert(f.snapshot().opens, qt.Equals, 3)
}

func TestExplicitPolicyDenialAndInvalidConfiguration(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	l := acquire(t, m, spec, "client")
	for _, name := range []string{"go_vulncheck", "go_future_mutation"} {
		result, _, err := l.CallTool(t.Context(), &mcp.CallToolParams{Name: name}, 0)
		c.Assert(result, qt.IsNil)
		c.Assert(err, qt.IsNotNil)
	}
	c.Assert(f.snapshot().calls, qt.Equals, 0)
	o := DefaultOptions()
	o.MaxInitializations = o.MaxContexts + 1
	_, err := New(f, o)
	code(t, err, contract.CodeInvalidConfiguration)
}

func TestDeliveryPinBlocksRefreshAndIgnoresHandlerReturnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := &fakeFactory{}
		spec := fixture(t, "one")
		m := newTestManager(t, f, nil)
		lease := acquire(t, m, spec, "client")
		// This test owns the synctest bubble and proves delivery ordering. A
		// retained kernel journal reader would keep that bubble permanently
		// active, while an ordinary scan still reports the change under test.
		replaceNativeInventory(t, lease, func(ctx context.Context) (watch.Snapshot, error) {
			return watch.Scan(ctx, lease.entry.watchOptions)
		})
		_, metadata, err := search(t, lease)
		c.Assert(err, qt.IsNil)
		handler, cancelHandler := context.WithCancel(t.Context())
		delivery, release, err := lease.PinDelivery(handler, metadata)
		c.Assert(err, qt.IsNil)
		t.Cleanup(release)
		cancelHandler()
		c.Assert(delivery.Err(), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600), qt.IsNil)
		finished := make(chan error, 1)
		go func() { _, _, err := search(t, lease); finished <- err }()
		synctest.Wait()
		c.Assert(f.snapshot().opens, qt.Equals, 1)
		c.Assert(m.Status().Deliveries, qt.Equals, 1)
		_, lateRelease, err := lease.PinDelivery(t.Context(), metadata)
		if lateRelease != nil {
			lateRelease()
		}
		code(t, err, contract.CodeNotReady)
		release()
		c.Assert(<-finished, qt.IsNil)
		c.Assert(m.Status().Deliveries, qt.Equals, 0)
		_, _, err = lease.PinDelivery(t.Context(), metadata)
		code(t, err, contract.CodeStaleGeneration)
	})
}

func TestDeliveryPinProtectsCacheRotationAndRetirementCancelsWrite(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, func(o *Options) { o.MaxSessionsPerShard = 1 })
	lease := acquire(t, m, spec, "client")
	_, metadata, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	_, release, err := lease.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.IsNil)
	t.Cleanup(release)
	m.sweep()
	c.Assert(f.snapshot().drains, qt.Equals, 0)
	release()
	m.sweep()
	c.Assert(f.snapshot().drains, qt.Equals, 1)
	_, metadata, err = search(t, lease)
	c.Assert(err, qt.IsNil)
	delivery, release, err := lease.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.IsNil)
	t.Cleanup(release)
	removed := make(chan error, 1)
	go func() { removed <- m.Remove(t.Context(), spec.Key) }()
	<-delivery.Done()
	c.Assert(delivery.Err(), qt.ErrorIs, context.Canceled)
	c.Assert(m.Status().Deliveries, qt.Equals, 1)
	release()
	c.Assert(<-removed, qt.IsNil)
	c.Assert(m.Status().Deliveries, qt.Equals, 0)
}

func TestWorkspaceDeclarationChangeRequiresNewResolvedContext(t *testing.T) {
	c := qt.New(t)
	f := &fakeFactory{}
	spec := fixture(t, "one")
	m := newTestManager(t, f, nil)
	declaration := filepath.Join(spec.Root, "go.mod")
	c.Assert(os.WriteFile(declaration, []byte("module before\n"), 0o600), qt.IsNil)
	spec.ConfigurationFiles = []string{declaration}
	spec.DeclarationFiles = []string{declaration}
	lease := acquire(t, m, spec, "client")
	_, _, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(declaration, []byte("module after\n"), 0o600), qt.IsNil)
	result, _, err := search(t, lease)
	code(t, err, contract.CodeStaleGeneration)
	c.Assert(result, qt.IsNil)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(m.Status().Contexts[0].Fresh, qt.IsFalse)
}

func TestDeliveryDeadlineCancelsWriteWithoutPrematurePinRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		spec := fixture(t, "one")
		m := newTestManager(t, &fakeFactory{}, nil)
		lease := acquire(t, m, spec, "client")
		freezeNativeInventory(t, m, lease)
		_, metadata, err := search(t, lease)
		c.Assert(err, qt.IsNil)
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		delivery, release, err := lease.PinDelivery(parent, metadata)
		c.Assert(err, qt.IsNil)
		t.Cleanup(release)
		<-delivery.Done()
		c.Assert(delivery.Err(), qt.ErrorIs, context.DeadlineExceeded)
		c.Assert(m.Status().Deliveries, qt.Equals, 1)
		release()
		c.Assert(m.Status().Deliveries, qt.Equals, 0)
	})
}

func TestDrainJoinsRetiringDeliveryAfterRemovalCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := &fakeFactory{}
		spec := fixture(t, "one")
		m := newTestManager(t, f, nil)
		lease := acquire(t, m, spec, "client")
		freezeNativeInventory(t, m, lease)
		_, metadata, err := search(t, lease)
		c.Assert(err, qt.IsNil)
		delivery, release, err := lease.PinDelivery(t.Context(), metadata)
		c.Assert(err, qt.IsNil)
		t.Cleanup(release)
		removal, cancel := context.WithCancel(t.Context())
		cancel()
		code(t, m.Remove(removal, spec.Key), contract.CodeCancelled)
		<-delivery.Done()
		status := m.Status()
		c.Assert(status.Closing, qt.Equals, 1)
		c.Assert(status.Contexts, qt.HasLen, 1)
		c.Assert(status.Contexts[0].State, qt.Equals, "closing")
		c.Assert(status.Contexts[0].ProjectID, qt.Equals, spec.ProjectID)
		c.Assert(status.Contexts[0].ShardKey, qt.Equals, spec.ShardKey)
		drained := make(chan error, 1)
		go func() { drained <- m.Drain(t.Context(), spec.ShardKey, "backend_upgrade") }()
		synctest.Wait()
		c.Assert(f.snapshot().drains, qt.Equals, 0)
		release()
		c.Assert(<-drained, qt.IsNil)
		c.Assert(f.snapshot().drains, qt.Equals, 1)
		c.Assert(m.Status().Contexts, qt.HasLen, 0)
		c.Assert(m.Status().Closing, qt.Equals, 0)
		c.Assert(m.Status().Deliveries, qt.Equals, 0)
	})
}
