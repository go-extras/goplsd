package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type replacingFactory struct {
	*fakeFactory
	replacements atomic.Int32
}

func (f *replacingFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	fake, ok := session.(*fakeSession)
	if !ok {
		return nil, errors.New("fake factory returned an unexpected session")
	}
	return &replacingSession{fakeSession: fake, factory: f}, nil
}

// replacingSession cannot absorb any change.
type replacingSession struct {
	*fakeSession
	factory *replacingFactory
}

func (s *replacingSession) ReconcileSnapshot(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), watch.SnapshotValidation) error {
	s.factory.replacements.Add(1)
	return ErrReplaceSession
}

// A reconciler that asks for replacement gets a new session within the same
// request; the context does not become degraded.
func TestReconcilerCanReplaceItsSession(t *testing.T) {
	c := qt.New(t)
	f := &replacingFactory{fakeFactory: &fakeFactory{}}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "replace")
	lease := acquire(t, m, spec, "reader")
	before := lease.Metadata()
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer, latest, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Fresh, qt.IsTrue)
	c.Assert(latest.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(f.replacements.Load(), qt.Equals, int32(1))
	stats := f.snapshot()
	c.Assert(stats.opens, qt.Equals, 2)
	c.Assert(stats.closes, qt.Equals, 1)
	for _, state := range m.Status().Contexts {
		c.Assert(state.State, qt.Equals, "ready")
	}
}

// A change can need a new session. If the request that has found it is canceled
// during the load, the context has no session, but the next client must get one.
func TestCanceledReloadDoesNotBlockTheNextClient(t *testing.T) {
	c := qt.New(t)
	loading, resume := make(chan struct{}, 2), make(chan struct{})
	f := &replacingFactory{fakeFactory: &fakeFactory{}}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "canceled-reload")
	first := acquire(t, m, spec, "first")
	f.onOpen = func(ctx context.Context) error {
		loading <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-resume:
			return nil
		}
	}
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	ask := func(ctx context.Context, lease *Lease) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0)
			done <- err
		}()
		return done
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := ask(ctx, first)
	<-loading
	cancel()
	code(t, <-canceled, contract.CodeCancelled)

	// While a request loads the context again, another client joins.
	repeated := ask(t.Context(), first)
	<-loading
	joined, err := m.AcquireInitialization(t.Context(), spec, "joined", 0)
	c.Assert(err, qt.IsNil)
	resume <- struct{}{}
	c.Assert(<-repeated, qt.IsNil)
	answer, _, err := joined.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(f.snapshot().opens, qt.Equals, 3)

	// Without such a request, the new client loads the context.
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("again"), 0o600), qt.IsNil)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	canceled = ask(ctx, first)
	<-loading
	cancel()
	code(t, <-canceled, contract.CodeCancelled)
	close(resume)
	next, err := m.AcquireInitialization(t.Context(), spec, "next", 0)
	c.Assert(err, qt.IsNil)
	answer, _, err = next.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "again")
	// The other clients attach again.
	code(t, <-ask(t.Context(), first), contract.CodeStaleGeneration)
}

// A client that joins a load learns when it began.
func TestAcquireReportsTheBeginOfTheLoad(t *testing.T) {
	c := qt.New(t)
	loading, resume := make(chan struct{}), make(chan struct{})
	f := &replacingFactory{fakeFactory: &fakeFactory{onOpen: func(context.Context) error {
		loading <- struct{}{}
		<-resume
		return nil
	}}}
	m := newTestManager(t, f, nil)
	start := time.Unix(1000, 0)
	clock := start
	m.mu.Lock()
	m.now = func() time.Time { return clock }
	m.mu.Unlock()
	pass := func(d time.Duration) {
		m.mu.Lock()
		clock = clock.Add(d)
		m.mu.Unlock()
	}
	spec := fixture(t, "loading")
	leases := make(chan *Lease, 2)
	join := func(name string) <-chan time.Time {
		reports := make(chan time.Time, 1)
		go func() {
			lease, err := m.Acquire(contract.WithLoadReport(t.Context(), func(began time.Time) { reports <- began }), spec, name, 0)
			c.Check(err, qt.IsNil)
			leases <- lease
		}()
		return reports
	}
	first := join("first")
	<-loading
	c.Assert((<-first).Equal(start), qt.IsTrue)
	pass(time.Minute)
	c.Assert((<-join("second")).Equal(start), qt.IsTrue)
	resume <- struct{}{}
	lease := <-leases
	<-leases

	// Nobody waits for a loaded project.
	third := join("third")
	<-leases
	c.Assert(third, qt.HasLen, 0)

	// A change can need a new load, long after the first one.
	pass(time.Hour)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	answered := make(chan error, 1)
	go func() {
		_, _, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
		answered <- err
	}()
	<-loading
	pass(time.Second)
	c.Assert((<-join("fourth")).Equal(start.Add(time.Minute+time.Hour)), qt.IsTrue)
	resume <- struct{}{}
	c.Assert(<-answered, qt.IsNil)
	<-leases
}

// A volume that does not answer must not stop the maintenance or collect more
// looks, and a new use of a project makes an old answer worthless.
func TestLookAtARemovedDirectory(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{}, func(o *Options) {
		o.IdleTTL, o.RecentTTL, o.RecentContexts = 5*time.Minute, time.Hour, 2
	})
	clock := time.Unix(1000, 0)
	m.mu.Lock()
	m.now = func() time.Time { return clock }
	m.mu.Unlock()
	pass := func(d time.Duration) {
		m.mu.Lock()
		clock = clock.Add(d)
		m.mu.Unlock()
		m.sweep()
	}
	spec, other := fixture(t, "volume"), fixture(t, "other")
	use := func(spec Spec) { c.Assert(acquire(t, m, spec, "client").Release(), qt.IsNil) }
	open := func(key string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.entries[key] != nil
	}
	use(spec)
	use(other)
	m.mu.Lock()
	e := m.entries[spec.Key]
	silent := &rootLook{entry: e, asked: e.asked, gone: make(chan bool, 1)}
	m.rootLook = silent
	m.mu.Unlock()
	c.Assert(os.RemoveAll(other.Root), qt.IsNil)
	pass(10 * time.Minute)
	m.mu.Lock()
	c.Assert(m.rootLook, qt.Equals, silent)
	m.mu.Unlock()
	c.Assert(open(spec.Key), qt.IsTrue)
	c.Assert(open(other.Key), qt.IsTrue)

	// The answer comes after a new use, and counts for nothing. The next look
	// is for the other project.
	use(spec)
	silent.gone <- true
	pass(10 * time.Minute)
	pass(time.Minute)
	c.Assert(open(spec.Key), qt.IsTrue)
	c.Assert(open(other.Key), qt.IsFalse)
	c.Assert(os.RemoveAll(spec.Root), qt.IsNil)
	pass(time.Minute)
	c.Assert(open(spec.Key), qt.IsFalse)
}
