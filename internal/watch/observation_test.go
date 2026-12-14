package watch

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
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

func TestObservationPollYieldsToRequestsBeforeScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests, polls atomic.Int32
		b := NewObservation(func(context.Context) (bool, error) {
			requests.Add(1)
			return true, nil
		})
		defer b.Close()
		b.startDelay = checkoutProofCohortWindow
		b.pollScan = func(context.Context) (bool, error) {
			polls.Add(1)
			return false, nil
		}
		poll := func() <-chan observationResult {
			out := make(chan observationResult, 1)
			go func() {
				current, err := b.ObservePoll(t.Context())
				out <- observationResult{current, err}
			}()
			return out
		}
		check := func(out <-chan observationResult, want bool) {
			t.Helper()
			if got := <-out; got.err != nil || got.current != want {
				t.Fatalf("batch returned %+v, want request=%t", got, want)
			}
		}
		check(poll(), false)
		first := poll()
		synctest.Wait()
		second := runObservation(b, t.Context())
		check(first, true)
		check(second, true)

		first = runObservation(b, t.Context())
		synctest.Wait()
		second = poll()
		check(first, true)
		check(second, true)
		check(poll(), false)
		if requests.Load() != 2 || polls.Load() != 2 {
			t.Fatalf("got %d request and %d periodic scans, want two of each", requests.Load(), polls.Load())
		}
	})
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

func TestObservationEnrollsCallersBeforeTheirCohortIsReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		batcher := NewObservation(func(context.Context) (bool, error) {
			scans.Add(1)
			return true, nil
		})
		batcher.startDelay = time.Hour
		defer batcher.Close()
		firstReady, otherReady := make(chan struct{}), make(chan struct{})
		results := make([]<-chan observationResult, 0, 4)
		results = append(results, runObservation(batcher, t.Context()))
		for _, ready := range []chan struct{}{firstReady, otherReady, otherReady} {
			out := make(chan observationResult, 1)
			results = append(results, out)
			go func() {
				current, err := batcher.ObserveAfter(t.Context(), func(context.Context) error {
					<-ready
					return nil
				})
				out <- observationResult{current, err}
			}()
		}
		synctest.Wait()
		if scans.Load() != 0 {
			t.Fatal("observation started before any caller was ready")
		}
		batcher.mu.Lock()
		waiters := batcher.pending.waiters
		batcher.mu.Unlock()
		if waiters != len(results) {
			t.Fatalf("cohort registered %d waiters, want %d", waiters, len(results))
		}
		close(firstReady)
		synctest.Wait()
		if scans.Load() != 1 {
			t.Fatal("ready cohort waited for the ordinary enrollment timer")
		}
		close(otherReady)
		synctest.Wait()
		for _, result := range results {
			if observed := <-result; !observed.current || observed.err != nil {
				t.Fatalf("cohort received %+v", observed)
			}
		}
		if scans.Load() != 1 {
			t.Fatalf("initial cohort used %d scans, want 1", scans.Load())
		}
	})
}

func TestObservationFailedReadinessLeavesNoPendingBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		batcher := NewObservation(func(context.Context) (bool, error) {
			scans.Add(1)
			return true, nil
		})
		defer batcher.Close()
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := batcher.ObserveAfter(ctx, func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			})
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled readiness returned %v", err)
		}
		if scans.Load() != 0 {
			t.Fatal("canceled readiness started a scan")
		}
		batcher.mu.Lock()
		pending := batcher.pending
		batcher.mu.Unlock()
		if pending != nil {
			t.Fatal("canceled readiness retained a pending batch")
		}
		if current, err := batcher.Observe(t.Context()); !current || err != nil || scans.Load() != 1 {
			t.Fatalf("next observation: current=%v scans=%d error=%v", current, scans.Load(), err)
		}
	})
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
