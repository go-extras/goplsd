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

func TestDelayedObservationSharesInitialCohort(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var scans atomic.Int32
	batcher := newDelayedObservationWithCleanup(func(context.Context) (bool, error) {
		scans.Add(1)
		return true, nil
	}, nil, time.Hour)
	t.Cleanup(batcher.Close)
	results := []<-chan observationResult{runObservation(batcher, ctx)}
	waitForPending(t, ctx, batcher, 1)
	batcher.mu.Lock()
	firstEpoch := batcher.startEpoch
	batcher.mu.Unlock()
	results = append(results, runObservation(batcher, ctx), runObservation(batcher, ctx))
	waitForPending(t, ctx, batcher, 3)
	batcher.mu.Lock()
	if batcher.startEpoch <= firstEpoch {
		batcher.mu.Unlock()
		t.Fatal("new callers did not defer the cohort start")
	}
	batcher.startEpoch++
	batcher.startTimer.Stop()
	batcher.startTimer = nil
	batcher.start()
	batcher.mu.Unlock()
	for _, result := range results {
		if observed := <-result; !observed.current || observed.err != nil {
			t.Fatalf("delayed cohort received %+v", observed)
		}
	}
	if scans.Load() != 1 {
		t.Fatalf("initial cohort used %d scans, want 1", scans.Load())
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
