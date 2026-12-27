package watch

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

type observationBatch[T any] struct {
	done      chan struct{}
	waiters   int
	ready     bool
	requested bool
	cancel    context.CancelFunc
	value     T
	err       error
}

// Observation takes one observation for the callers registered before
// it starts. Arrivals during a scan wait for the next scan, even if the active
// scan hasn't reached their files. A queued or completed scan is never cached
// as evidence for a later call.
type Observation[T any] struct {
	mu         sync.Mutex
	scan       func(context.Context) (T, error)
	pollScan   func(context.Context) (T, error)
	cleanup    func()
	active     *observationBatch[T]
	pending    *observationBatch[T]
	startDelay time.Duration
	startTimer *time.Timer
	closed     bool
	once       sync.Once
	fullScans  *atomic.Pointer[string]
}

// The reasons that FullScans reports.
const (
	// FullScansWatchLimit: the user has no inotify instances or watches left, or
	// no fanotify marks for a scope that needs them.
	FullScansWatchLimit = "watch-limit"
	// FullScansNoFileEvents: fanotify cannot report changes of the files,
	// for example because the container denies it. For most checkouts, a scan
	// every few seconds is enough then.
	FullScansNoFileEvents = "no-file-events"
	// FullScansFilesystem: part of the checkout is on a filesystem other than
	// ext4, XFS, Btrfs or tmpfs, or is reached through a link.
	FullScansFilesystem = "unsupported-filesystem"
)

// FullScans says why observations have to read the whole scope although this
// system can report changes. It names only reasons that last. It is
// empty when kernel events can prove that nothing changed, after a passing
// failure such as a file open for writing, and on systems where goplsd always
// scans.
func (b *Observation[T]) FullScans() string {
	if b == nil || b.fullScans == nil {
		return ""
	}
	if reason := b.fullScans.Load(); reason != nil {
		return *reason
	}
	return ""
}

func NewObservation[T any](scan func(context.Context) (T, error)) *Observation[T] {
	return &Observation[T]{scan: scan}
}

func newObservationWithCleanup[T any](scan func(context.Context) (T, error), cleanup func()) *Observation[T] {
	return &Observation[T]{scan: scan, cleanup: cleanup}
}

func (b *Observation[T]) Observe(ctx context.Context) (T, error) {
	return b.ObserveAfter(ctx, nil)
}

// ObservePoll enrolls a periodic check. If a request joins before the
// scan starts, the whole batch runs at the request's parallelism.
func (b *Observation[T]) ObservePoll(ctx context.Context) (T, error) {
	return b.observe(ctx, nil, true)
}

// ObserveAfter enrolls a caller before it waits for its cohort. A caller that
// has already completed its lookup can share a scan started by a ready peer.
// The callback runs synchronously and never holds the observation lock.
func (b *Observation[T]) ObserveAfter(ctx context.Context, ready func(context.Context) error) (T, error) {
	return b.observe(ctx, ready, false)
}

// ObserveUndisturbed does not wait for a cohort. It repeats an observation that
// has met a Go file at the moment when another program saved it.
func (b *Observation[T]) ObserveUndisturbed(ctx context.Context) (T, error) {
	return untilUndisturbed(ctx, func() (T, error) {
		return b.ObserveAfter(ctx, func(context.Context) error { return nil })
	})
}

func (b *Observation[T]) observe(ctx context.Context, ready func(context.Context) error, poll bool) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return zero, context.Canceled
	}
	if b.pending == nil {
		b.pending = &observationBatch[T]{done: make(chan struct{})}
	}
	batch := b.pending
	batch.waiters++
	if !poll {
		batch.requested = true
	}
	if ready == nil {
		batch.ready = true
		b.scheduleStart()
	}
	b.mu.Unlock()
	defer b.leave(batch)
	if ready != nil {
		if err := ready(ctx); err != nil {
			return zero, err
		}
		b.mu.Lock()
		if b.pending == batch {
			batch.ready = true
			b.start()
		}
		b.mu.Unlock()
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-batch.done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return batch.value, batch.err
	}
}

// Close rejects new observers, cancels pending work, and joins active I/O.
func (b *Observation[T]) Close() {
	b.mu.Lock()
	b.closed = true
	b.stopStartTimer()
	if b.pending != nil {
		b.pending.err = context.Canceled
		close(b.pending.done)
		b.pending = nil
	}
	active := b.active
	if active != nil {
		active.cancel()
	}
	b.mu.Unlock()
	if active != nil {
		<-active.done
	}
	b.once.Do(func() {
		if b.cleanup != nil {
			b.cleanup()
		}
	})
}

func (b *Observation[T]) leave(batch *observationBatch[T]) {
	b.mu.Lock()
	defer b.mu.Unlock()
	batch.waiters--
	if batch.waiters != 0 {
		return
	}
	if b.pending == batch {
		b.pending = nil
		b.stopStartTimer()
	}
	if b.active == batch {
		batch.cancel()
	}
}

// scheduleStart gives callers without a ready callback a bounded enrollment
// window. A ready cohort can start immediately and cancel this window.
func (b *Observation[T]) scheduleStart() {
	if b.active != nil || b.startTimer != nil {
		return
	}
	if b.startDelay <= 0 {
		b.start()
		return
	}
	batch := b.pending
	b.startTimer = time.AfterFunc(b.startDelay, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		// A canceled timer's callback must not start a later batch.
		if b.pending == batch {
			b.start()
		}
	})
}

func (b *Observation[T]) stopStartTimer() {
	if b.startTimer != nil {
		b.startTimer.Stop()
		b.startTimer = nil
	}
}

// start runs under mu. The batch owns the worker context until the last
// waiter leaves. A pending batch starts only after a waiter is ready.
func (b *Observation[T]) start() {
	if b.closed || b.active != nil || b.pending == nil || !b.pending.ready {
		return
	}
	b.stopStartTimer()
	batch := b.pending
	b.pending = nil
	b.active = batch
	ctx, cancel := context.WithCancel(context.Background())
	batch.cancel = cancel
	scan := b.scan
	if !batch.requested && b.pollScan != nil {
		scan = b.pollScan
	}
	go func() {
		value, err := scan(ctx)
		if err == nil {
			err = ctx.Err()
		}
		cancel()
		b.mu.Lock()
		batch.value, batch.err = value, err
		close(batch.done)
		b.active = nil
		b.start()
		b.mu.Unlock()
	}()
}
