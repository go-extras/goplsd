package editor

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestAttachedAgentObservesBeforeSemanticLane(t *testing.T) {
	c := qt.New(t)
	s := refreshingProxy(t).session
	observed := make(chan struct{}, 1)
	s.refreshInputs = watch.NewCheckoutSnapshotObservation(s.watchOptions, s.inventory, func(watch.Snapshot) {
		observed <- struct{}{}
	})
	t.Cleanup(s.refreshInputs.Close)
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })

	c.Assert(s.lock(t.Context()), qt.IsNil)
	defer s.unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, _, _, call, err := binding.begin(ctx, 0, 0)
		if call != nil {
			call.finish()
		}
		done <- err
	}()
	select {
	case <-observed:
		// The complete filesystem observation finished while the semantic lane
		// remained occupied. The attached request now waits only to publish it.
	case <-time.After(time.Second):
		t.Fatal("attached request kept its filesystem observation behind the semantic lane")
	}
	cancel()
	c.Assert(<-done, qt.ErrorIs, context.Canceled)
}

func TestEditorRefreshInputsShareConcurrentObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		s := refreshingProxy(t).session
		var scans atomic.Int32
		s.refreshInputs = watch.NewCheckoutSnapshotObservation(s.watchOptions, s.inventory, func(snapshot watch.Snapshot) {
			scans.Add(1)
			s.recordInputScan(snapshot)
		})
		defer s.refreshInputs.Close()

		const callers = 8
		start := make(chan struct{})
		results := make(chan error, callers)
		for range callers {
			go func() {
				<-start
				_, err := s.observeInputs(t.Context(), s.inventory, requestRefresh)
				results <- err
			}()
		}
		close(start)
		// Fake time cannot advance to the observation cohort timer until every
		// runnable caller has enrolled or blocked. The exact-one-scan assertion
		// therefore tests a controlled cohort rather than scheduler timing.
		synctest.Wait()
		for range callers {
			c.Assert(<-results, qt.IsNil)
		}
		c.Assert(scans.Load(), qt.Equals, int32(1))
		s.mu.Lock()
		info := s.info
		s.mu.Unlock()
		c.Assert(info.DiskProofs, qt.Equals, uint64(callers))
		c.Assert(info.DiskScans, qt.Equals, uint64(1))
	})
}

func TestAttachedResultObservationReleasesLaneAndRejectsConcurrentMutation(t *testing.T) {
	c := qt.New(t)
	s := refreshingProxy(t).session
	started := make(chan struct{})
	releaseScan := make(chan struct{})
	s.refreshInputs = watch.NewCheckoutSnapshotObservation(s.watchOptions, s.inventory, func(watch.Snapshot) {
		close(started)
		<-releaseScan
	})
	t.Cleanup(s.refreshInputs.Close)
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })

	c.Assert(s.lock(t.Context()), qt.IsNil)
	call := &bindingCall{session: s, locked: true}
	metadata := s.metadata("agent")
	done := make(chan error, 1)
	go func() { done <- binding.accept(t.Context(), call, metadata, s.inventory, nil) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("result observation did not start")
	}
	// Result validation is doing filesystem I/O, but a concurrent editor
	// mutation can enter the semantic lane. The metadata fence below must then
	// reject the older result after validation reacquires the lane.
	c.Assert(s.lock(t.Context()), qt.IsNil)
	s.mu.Lock()
	s.info.DocumentSequence++
	s.replaceDeliveryLocked()
	s.mu.Unlock()
	s.unlock()
	close(releaseScan)
	var failure *contract.Error
	c.Assert(<-done, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)
	call.finish()
}

func TestReleasedBindingReportsStaleGeneration(t *testing.T) {
	c := qt.New(t)
	s := proxy(t).session
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	metadata := s.metadata("agent")
	// The editor's disconnect releases every attached binding. Its agent must
	// learn that the handle expired, not that the editor is busy, whether the
	// call is starting or its result is being delivered.
	c.Assert(s.closeBindings(), qt.IsNil)
	_, _, _, _, call, err := binding.begin(t.Context(), 0, 0)
	c.Assert(call, qt.IsNil)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	_, release, err := binding.PinDelivery(t.Context(), metadata)
	c.Assert(release, qt.IsNil)
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeStaleGeneration)
}
