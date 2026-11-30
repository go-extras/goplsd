package semanticindex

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

func runObservation(b *observationBatcher, ctx context.Context, scan func(context.Context) (bool, error)) <-chan observationResult {
	out := make(chan observationResult, 1)
	go func() {
		current, err := b.observe(ctx, scan)
		out <- observationResult{current, err}
	}()
	return out
}

func waitForPending(t *testing.T, ctx context.Context, b *observationBatcher, count int) {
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
	var batcher observationBatcher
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
	first := runObservation(&batcher, ctx, scan)
	select {
	case <-firstScanning:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := runObservation(&batcher, ctx, scan)
	third := runObservation(&batcher, ctx, scan)
	waitForPending(t, ctx, &batcher, 2)
	close(release)
	if result := <-first; result.current || result.err != nil {
		t.Fatalf("first caller received %+v", result)
	}
	for _, out := range []<-chan observationResult{second, third} {
		if result := <-out; !result.current || result.err != nil {
			t.Fatalf("queued caller received %+v", result)
		}
	}
	if current, err := batcher.observe(ctx, scan); current || err != nil || scans.Load() != 3 {
		t.Fatalf("later call received current=%t, err=%v after %d scans", current, err, scans.Load())
	}
}

func TestObservationCancellationKeepsOtherWaitersAndStopsUnusedScan(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	var batcher observationBatcher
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
	first := runObservation(&batcher, primary, scan)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	secondary, cancelSecondary := context.WithCancel(ctx)
	defer cancelSecondary()
	second := runObservation(&batcher, secondary, scan)
	third := runObservation(&batcher, ctx, scan)
	waitForPending(t, ctx, &batcher, 2)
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
