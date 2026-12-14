package manager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestBusyKeeperDoesNotConsumeGlobalSlots(t *testing.T) {
	for _, test := range []struct{ name, client string }{
		{"same client", "busy"},
		{"independent client", "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				m := newTestManager(t, &fakeFactory{}, func(o *Options) { o.MaxConcurrent = 2 })
				busy, idle := &entry{op: make(chan struct{}, 1)}, &entry{op: make(chan struct{}, 1)}
				owner, err := m.admitLane(t.Context(), "busy", 1, busy)
				c.Assert(err, qt.IsNil)
				t.Cleanup(owner.release)
				queued := make(chan error, 1)
				go func() {
					p, err := m.admitLane(t.Context(), "busy", 1, busy)
					if p != nil {
						p.release()
					}
					queued <- err
				}()
				synctest.Wait()
				status := m.Status()
				c.Assert(status.Active, qt.Equals, 1)
				c.Assert(status.Queued, qt.Equals, 1)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				other, err := m.admitLane(ctx, test.client, 1, idle)
				c.Assert(err, qt.IsNil)
				other.release()
				owner.release()
				c.Assert(<-queued, qt.IsNil)
				c.Assert(m.Status().Pending, qt.Equals, 0)
			})
		})
	}
}

func TestCopySpecDetachesNestedConfigurationWithoutMutatingCaller(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "one")
	spec.Configuration = map[string]any{
		"nested": map[string]any{"value": "before"},
		"raw":    json.RawMessage(`{"enabled":true}`),
	}
	retained, err := copySpec(spec)
	c.Assert(err, qt.IsNil)
	c.Assert(spec.Configuration["raw"], qt.DeepEquals, json.RawMessage(`{"enabled":true}`))
	callerNested, ok := spec.Configuration["nested"].(map[string]any)
	c.Assert(ok, qt.IsTrue)
	callerNested["value"] = "after"
	spec.Configuration["new"] = true
	retainedNested, ok := retained.Configuration["nested"].(map[string]any)
	c.Assert(ok, qt.IsTrue)
	c.Assert(retainedNested["value"], qt.Equals, "before")
	_, exists := retained.Configuration["new"]
	c.Assert(exists, qt.IsFalse)
}

func TestAcquireRetriesInitializationSlotTimeoutWithoutDiskChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		spec := fixture(t, "one")
		f := &fakeFactory{}
		m := newTestManager(t, f, func(o *Options) {
			o.MaxInitializations = 1
			o.InitializationTimeout = time.Second
		})
		m.initializing <- struct{}{}
		var once sync.Once
		releaseSlot := func() { once.Do(func() { <-m.initializing }) }
		t.Cleanup(releaseSlot)
		_, err := m.Acquire(t.Context(), spec, "first", 0)
		code(t, err, contract.CodeTimeout)
		c.Assert(f.snapshot().opens, qt.Equals, 0)
		c.Assert(m.Status().Contexts[0].InventoryFiles, qt.Equals, 0)
		releaseSlot()
		lease := acquire(t, m, spec, "retry")
		_, metadata, err := search(t, lease)
		c.Assert(err, qt.IsNil)
		c.Assert(metadata.Fresh, qt.IsTrue)
		c.Assert(f.snapshot().opens, qt.Equals, 1)
	})
}

func TestInventoryFailureDoesNotChargeKeeperSessionBudget(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "one")
	overflow := filepath.Join(spec.Root, "overflow.txt")
	c.Assert(os.WriteFile(overflow, make([]byte, 32), 0o600), qt.IsNil)
	f := &fakeFactory{}
	m := newTestManager(t, f, func(o *Options) { o.MaxInventoryBytes = 16; o.MaxSessionsPerShard = 1 })
	_, err := m.Acquire(t.Context(), spec, "first", 0)
	code(t, err, contract.CodeResourceExhausted)
	m.mu.Lock()
	uses := m.shardUses[spec.ShardKey]
	m.mu.Unlock()
	c.Assert(uses, qt.Equals, 0)
	c.Assert(f.snapshot().opens, qt.Equals, 0)
	c.Assert(m.Remove(t.Context(), spec.Key), qt.IsNil)
	c.Assert(f.snapshot().drains, qt.Equals, 0)
	c.Assert(os.Remove(overflow), qt.IsNil)
	lease := acquire(t, m, spec, "retry")
	_, _, err = search(t, lease)
	c.Assert(err, qt.IsNil)
}

func TestRefreshRecoversAfterCachedSessionCloseFailure(t *testing.T) {
	for _, test := range []struct {
		name    string
		delayed bool
	}{
		{"completed with error", false},
		{"completion after timeout", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "one")
			f := &fakeFactory{}
			m := newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "client")
			before := lease.Metadata()
			old := f.snapshot().sessions[0]
			// Cleanup joins even when a fatal assertion interrupts the delayed case.
			t.Cleanup(old.completeClose)
			var closes atomic.Int32
			failure := errors.New("completed cleanup error")
			if test.delayed {
				failure = context.DeadlineExceeded
			}
			f.mu.Lock()
			f.onClose = func(_ context.Context, session *fakeSession) error {
				if session != old {
					session.completeClose()
					return nil
				}
				closes.Add(1)
				if !test.delayed {
					session.completeClose()
				}
				return failure
			}
			f.mu.Unlock()
			c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600), qt.IsNil)
			result, _, err := search(t, lease)
			c.Assert(result, qt.IsNil)
			want := contract.CodeBackendFailure
			if test.delayed {
				want = contract.CodeTimeout
			}
			code(t, err, want)
			c.Assert(f.snapshot().opens, qt.Equals, 1)
			if test.delayed {
				// A closing keeper has no live subscriptions. Polling must remain
				// safe, and no replacement may open before its Done signal.
				m.sweep()
				_, _, err = search(t, lease)
				code(t, err, contract.CodeTimeout)
				c.Assert(f.snapshot().opens, qt.Equals, 1)
				old.completeClose()
			}
			oldCloseCalls := closes.Load()
			result, after, err := search(t, lease)
			c.Assert(err, qt.IsNil)
			c.Assert(resultText(t, result), qt.Equals, "updated")
			c.Assert(after.Identity.Generation > before.Identity.Generation, qt.IsTrue)
			c.Assert(closes.Load(), qt.Equals, oldCloseCalls)
			c.Assert(f.snapshot().opens, qt.Equals, 2)
		})
	}
}

func TestRetirementContinuesAfterTimeoutAndRepeatedRemoveJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		spec, next := fixture(t, "one"), fixture(t, "next")
		f := &fakeFactory{}
		m := newTestManager(t, f, func(o *Options) {
			o.MaxContexts = 1
			o.MaxInitializations = 1
			o.CloseTimeout = time.Second
		})
		lease := acquire(t, m, spec, "client")
		freezeNativeInventory(t, m, lease)
		started, allow := make(chan struct{}), make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(allow) }) }
		t.Cleanup(unblock)
		f.mu.Lock()
		f.onCall = func(_ context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			close(started)
			<-allow // Deliberately outlive both the request and forced close.
			return nativeResult(s.loaded), nil
		}
		f.mu.Unlock()
		called := make(chan error, 1)
		go func() { _, _, err := search(t, lease); called <- err }()
		<-started
		ctx, cancel := context.WithTimeout(t.Context(), time.Second/2)
		defer cancel()
		code(t, m.Remove(ctx, spec.Key), contract.CodeTimeout)
		time.Sleep(3 * time.Second)
		c.Assert(f.snapshot().closes, qt.Equals, 1)
		c.Assert(m.Status().Closing, qt.Equals, 1)
		joined := make(chan error, 1)
		go func() { joined <- m.Remove(t.Context(), spec.Key) }()
		synctest.Wait()
		var returned bool
		select {
		case err := <-joined:
			c.Check(err, qt.IsNil)
			returned = true
		default:
		}
		c.Assert(returned, qt.IsFalse)
		_, err := m.Acquire(t.Context(), next, "too early", 0)
		code(t, err, contract.CodeOverloaded)
		unblock()
		code(t, <-called, contract.CodeCancelled)
		c.Assert(<-joined, qt.IsNil)
		c.Assert(m.Status().Closing, qt.Equals, 0)
		c.Assert(m.Status().Contexts, qt.HasLen, 0)
		f.mu.Lock()
		f.onCall = nil
		f.mu.Unlock()
		fresh := acquire(t, m, next, "new")
		_, _, err = search(t, fresh)
		c.Assert(err, qt.IsNil)
	})
}

func TestRetirementWaitsForSessionCompletionAfterCloseTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		spec := fixture(t, "one")
		f := &fakeFactory{}
		m := newTestManager(t, f, nil)
		lease := acquire(t, m, spec, "client")
		freezeNativeInventory(t, m, lease)
		old := f.snapshot().sessions[0]
		t.Cleanup(old.completeClose)
		f.mu.Lock()
		f.onClose = func(context.Context, *fakeSession) error { return context.DeadlineExceeded }
		f.mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		code(t, m.Remove(ctx, spec.Key), contract.CodeTimeout)
		c.Assert(m.Status().Closing, qt.Equals, 1)
		c.Assert(f.snapshot().drains, qt.Equals, 0)
		joined := make(chan error, 1)
		go func() { joined <- m.Remove(t.Context(), spec.Key) }()
		synctest.Wait()
		old.completeClose()
		c.Assert(<-joined, qt.IsNil)
		c.Assert(m.Status().Closing, qt.Equals, 0)
		c.Assert(f.snapshot().drains, qt.Equals, 1)
	})
}
