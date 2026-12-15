package manager

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestSameKeeperWaitersPreserveGlobalEnqueueOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, &fakeFactory{}, func(o *Options) { o.MaxConcurrent = 2 })
		lane := &entry{op: make(chan struct{}, 1)}
		owner, err := m.admitLane(t.Context(), "owner", 0, lane)
		c.Assert(err, qt.IsNil)
		t.Cleanup(owner.release)
		type result struct {
			name   string
			permit *permit
			err    error
		}
		results := make(chan result, 3)
		for _, request := range []struct{ client, name string }{{"a", "a1"}, {"a", "a2"}, {"b", "b1"}} {
			go func() {
				p, err := m.admitLane(t.Context(), request.client, 0, lane)
				results <- result{request.name, p, err}
			}()
			synctest.Wait()
		}
		other, err := m.admitLane(t.Context(), "a", 0, &entry{op: make(chan struct{}, 1)})
		c.Assert(err, qt.IsNil)
		other.release()
		owner.release()
		for _, name := range []string{"a1", "a2", "b1"} {
			got := <-results
			c.Assert(got.err, qt.IsNil)
			got.permit.release()
			c.Assert(got.name, qt.Equals, name)
		}
		c.Assert(m.Status().Pending, qt.Equals, 0)
		m.mu.Lock()
		lanes := len(m.laneQueues)
		m.mu.Unlock()
		c.Assert(lanes, qt.Equals, 0)
	})
}

func TestCancelledOldestKeeperWaiterUnblocksTheNextClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, &fakeFactory{}, nil)
		lane := &entry{op: make(chan struct{}, 1)}
		owner, err := m.admitLane(t.Context(), "owner", 0, lane)
		c.Assert(err, qt.IsNil)
		t.Cleanup(owner.release)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		go func() {
			p, err := m.admitLane(ctx, "first", 0, lane)
			if p != nil {
				p.release()
			}
			first <- err
		}()
		synctest.Wait()
		second := make(chan error, 1)
		go func() {
			p, err := m.admitLane(t.Context(), "second", 0, lane)
			if p != nil {
				p.release()
			}
			second <- err
		}()
		synctest.Wait()
		cancel()
		code(t, <-first, contract.CodeCancelled)
		owner.release()
		c.Assert(<-second, qt.IsNil)
		c.Assert(m.Status().Pending, qt.Equals, 0)
	})
}

func TestMaintenanceDoesNotJoinUnfinishedIdleRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		stalled, healthy := fixture(t, "stalled"), fixture(t, "healthy")
		healthy.ShardKey = "healthy"
		f := &fakeFactory{}
		m := newTestManager(t, f, func(o *Options) { o.IdleTTL = time.Second; o.MaxSessionsPerShard = 1 })
		clock := time.Unix(100, 0)
		m.now = func() time.Time { return clock }
		idle := acquire(t, m, stalled, "idle")
		active := acquire(t, m, healthy, "active")
		freezeNativeInventory(t, m, idle)
		freezeNativeInventory(t, m, active)
		old := f.snapshot().sessions[0]
		t.Cleanup(old.completeClose)
		f.mu.Lock()
		f.onClose = func(_ context.Context, session *fakeSession) error {
			if session == old {
				return context.DeadlineExceeded
			}
			session.completeClose()
			return nil
		}
		f.mu.Unlock()
		c.Assert(idle.Release(), qt.IsNil)
		clock = clock.Add(2 * time.Second)
		swept := make(chan struct{})
		go func() { m.sweep(); close(swept) }()
		synctest.Wait()
		var completed bool
		select {
		case <-swept:
			completed = true
		default:
		}
		c.Assert(completed, qt.IsTrue)
		c.Assert(m.Status().Closing, qt.Equals, 1)
		c.Assert(f.snapshot().drains, qt.Equals, 1)
		_, metadata, err := search(t, active)
		c.Assert(err, qt.IsNil)
		c.Assert(metadata.Fresh, qt.IsTrue)
		old.completeClose()
		c.Assert(m.Remove(t.Context(), stalled.Key), qt.IsNil)
	})
}

type startupProbeError func() bool

func (startupProbeError) Error() string                    { return "missing tool" }
func (probe startupProbeError) StartupInputsChanged() bool { return probe() }

func TestFailedStartupRechecksExternalInputsOnTheNextAcquire(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "one")
	var probes int
	changed := false
	cause := startupProbeError(func() bool {
		probes++
		return changed
	})
	f := &fakeFactory{}
	f.onBarrier = func(_ context.Context, session *fakeSession) error {
		return contract.NewError(contract.CodeWorkspaceLoadFailed, session.identity, cause)
	}
	m := newTestManager(t, f, nil)
	refused := func() {
		t.Helper()
		lease, err := m.Acquire(t.Context(), spec, "client", 0)
		code(t, err, contract.CodeWorkspaceLoadFailed)
		c.Assert(lease, qt.IsNil)
	}
	refused()
	c.Assert(probes, qt.Equals, 0)
	refused()
	c.Assert(probes, qt.Equals, 1)
	c.Assert(f.snapshot().opens, qt.Equals, 1)

	// If the tool disappears again during startup, return that new failure
	// even when the probe would immediately report another change.
	changed = true
	refused()
	c.Assert(probes, qt.Equals, 2)
	c.Assert(f.snapshot().opens, qt.Equals, 2)
}

func TestAcquireRejectsFailedStartupUntilKeeperCleanupCompletes(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "one")
	f := &fakeFactory{}
	m := newTestManager(t, f, nil)
	f.onBarrier = func(_ context.Context, session *fakeSession) error {
		if session.identity.Generation == 1 {
			return contract.NewError(contract.CodeNotReady, session.identity, nil)
		}
		return nil
	}
	f.onClose = func(_ context.Context, session *fakeSession) error {
		if session.identity.Generation == 1 {
			return context.DeadlineExceeded
		}
		session.completeClose()
		return nil
	}
	first, err := m.Acquire(t.Context(), spec, "first", 0)
	old := f.snapshot().sessions[0]
	t.Cleanup(old.completeClose)
	code(t, err, contract.CodeNotReady)
	c.Assert(first, qt.IsNil)
	second, err := m.Acquire(t.Context(), spec, "second", 0)
	code(t, err, contract.CodeNotReady)
	c.Assert(second, qt.IsNil)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	status := m.Status()
	c.Assert(status.Contexts, qt.HasLen, 1)
	c.Assert(status.Contexts[0].State, qt.Equals, "failed")
	c.Assert(status.Contexts[0].Clients, qt.Equals, 0)
	old.completeClose()
	lease := acquire(t, m, spec, "retry")
	_, metadata, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(f.snapshot().opens, qt.Equals, 2)
}
