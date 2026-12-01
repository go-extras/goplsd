package watch

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type observationResult struct {
	current bool
	err     error
}

func runObservation(b *Observation[bool], ctx context.Context) <-chan observationResult {
	out := make(chan observationResult, 1)
	go func() {
		current, err := b.Observe(ctx)
		out <- observationResult{current, err}
	}()
	return out
}

func waitForPending(t *testing.T, ctx context.Context, b *Observation[bool], count int) {
	t.Helper()
	for ctx.Err() == nil {
		b.mu.Lock()
		ready := b.pending != nil && b.pending.waiters == count
		b.mu.Unlock()
		if ready {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("pending batch never reached %d waiters: %v", count, ctx.Err())
}

func TestObservationSharesOnlyWithCallersRegisteredBeforeScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var scans atomic.Int32
	firstScanning, release := make(chan struct{}), make(chan struct{})
	scan := func(ctx context.Context) (bool, error) {
		switch scans.Add(1) {
		case 1:
			close(firstScanning)
			select {
			case <-release:
			case <-ctx.Done():
				return false, ctx.Err()
			}
			return false, nil
		case 2:
			return true, nil
		default:
			return false, nil
		}
	}
	batcher := NewObservation(scan)
	t.Cleanup(batcher.Close)
	first := runObservation(batcher, ctx)
	select {
	case <-firstScanning:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := runObservation(batcher, ctx)
	third := runObservation(batcher, ctx)
	waitForPending(t, ctx, batcher, 2)
	close(release)
	if result := <-first; result.current || result.err != nil {
		t.Fatalf("first caller received %+v", result)
	}
	for _, out := range []<-chan observationResult{second, third} {
		if result := <-out; !result.current || result.err != nil {
			t.Fatalf("queued caller received %+v", result)
		}
	}
	if current, err := batcher.Observe(ctx); current || err != nil || scans.Load() != 3 {
		t.Fatalf("later call received current=%t, err=%v after %d scans", current, err, scans.Load())
	}
}

func TestObservationCancellationKeepsOtherWaitersAndStopsUnusedScan(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	var scans atomic.Int32
	started, joined := make(chan struct{}), make(chan struct{})
	scan := func(ctx context.Context) (bool, error) {
		if scans.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			close(joined)
			return false, ctx.Err()
		}
		return true, nil
	}
	primary, cancelPrimary := context.WithCancel(ctx)
	defer cancelPrimary()
	batcher := NewObservation(scan)
	t.Cleanup(batcher.Close)
	first := runObservation(batcher, primary)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	secondary, cancelSecondary := context.WithCancel(ctx)
	defer cancelSecondary()
	second := runObservation(batcher, secondary)
	third := runObservation(batcher, ctx)
	waitForPending(t, ctx, batcher, 2)
	cancelSecondary()
	if result := <-second; !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled queued caller received %+v", result)
	}
	cancelPrimary()
	if result := <-first; !errors.Is(result.err, context.Canceled) {
		t.Fatalf("canceled active caller received %+v", result)
	}
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if result := <-third; !result.current || result.err != nil || scans.Load() != 2 {
		t.Fatalf("remaining caller received %+v after %d scans", result, scans.Load())
	}
}

func TestObservationCloseJoinsActiveIOAndRejectsQueuedObservers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, interrupted, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	b := NewObservation(func(worker context.Context) (bool, error) {
		close(started)
		<-worker.Done()
		close(interrupted)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return true, nil
	})
	first := runObservation(b, ctx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("worker did not start")
	}
	second := runObservation(b, ctx)
	waitForPending(t, ctx, b, 1)
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("closing did not cancel the worker")
	}
	if outcome := <-second; !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("queued observer received %v", outcome.err)
	}
	select {
	case <-closed:
		t.Fatal("closed before the active read returned")
	default:
	}
	close(release)
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("did not join the active read")
	}
	if outcome := <-first; !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("active observer received %v", outcome.err)
	}
	if _, err := b.Observe(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("new observer received %v", err)
	}
}

func TestObservationRegistrationJoinsOnlyALiveNewerScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var scans atomic.Int32
	var changed atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	batcher := NewObservation(func(scanCtx context.Context) (bool, error) {
		current := !changed.Load()
		if scans.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-scanCtx.Done():
				return false, scanCtx.Err()
			}
		}
		return current, nil
	})
	t.Cleanup(batcher.Close)
	primary, cancelPrimary := context.WithCancel(ctx)
	defer cancelPrimary()
	earlyRegistration := time.Now().Add(-time.Nanosecond)
	first := runObservation(batcher, primary)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	changed.Store(true)
	join := func(registeredAt time.Time) <-chan observationResult {
		result := make(chan observationResult, 1)
		go func() {
			current, err := batcher.ObserveRegistered(ctx, registeredAt)
			result <- observationResult{current, err}
		}()
		return result
	}
	early := join(earlyRegistration)
	late := join(time.Now())
	waitForPending(t, ctx, batcher, 1)
	for {
		batcher.mu.Lock()
		joined := batcher.active != nil && batcher.active.waiters == 2
		batcher.mu.Unlock()
		if joined {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("the early registration did not join the active scan")
		}
		runtime.Gosched()
	}
	cancelPrimary()
	if outcome := <-first; !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("canceling the original observer returned %+v", outcome)
	}
	close(release)
	if outcome := <-early; !outcome.current || outcome.err != nil {
		t.Fatalf("early observer did not retain the active scan: %+v", outcome)
	}
	if outcome := <-late; outcome.current || outcome.err != nil {
		t.Fatalf("observer registered after the dependency change received %+v", outcome)
	}
	if current, err := batcher.ObserveRegistered(ctx, earlyRegistration); current || err != nil || scans.Load() != 3 {
		t.Fatalf("a new call reused completed evidence: current=%t, err=%v, scans=%d", current, err, scans.Load())
	}
}
