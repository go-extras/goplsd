package watch

import (
	"context"
	"sync"
	"time"
)

type observationBatch[T any] struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	value   T
	err     error
}

// Observation takes one observation for the callers registered before
// it starts. Arrivals during a scan wait for the next scan, even if the active
// scan hasn't reached their files. A queued or completed scan is never cached
// as evidence for a later call.
type Observation[T any] struct {
	mu         sync.Mutex
	scan       func(context.Context) (T, error)
	cleanup    func()
	active     *observationBatch[T]
	pending    *observationBatch[T]
	startDelay time.Duration
	startTimer *time.Timer
	closed     bool
	once       sync.Once
}

func NewObservation[T any](scan func(context.Context) (T, error)) *Observation[T] {
	return &Observation[T]{scan: scan}
}

func newObservationWithCleanup[T any](scan func(context.Context) (T, error), cleanup func()) *Observation[T] {
	return &Observation[T]{scan: scan, cleanup: cleanup}
}

func newDelayedObservationWithCleanup[T any](scan func(context.Context) (T, error), cleanup func(), delay time.Duration) *Observation[T] {
	return &Observation[T]{scan: scan, cleanup: cleanup, startDelay: delay}
}

func (b *Observation[T]) Observe(ctx context.Context) (T, error) {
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
	b.scheduleStart()
	b.mu.Unlock()
	defer b.leave(batch)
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
	if b.startTimer != nil {
		b.startTimer.Stop()
		b.startTimer = nil
	}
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
		if b.startTimer != nil {
			b.startTimer.Stop()
			b.startTimer = nil
		}
	}
	if b.active == batch {
		batch.cancel()
	}
}

// scheduleStart gives the first batch a bounded cohort window. Callers that
// arrive while an active scan is running already share the pending batch and
// therefore start immediately when that scan completes.
func (b *Observation[T]) scheduleStart() {
	if b.closed || b.active != nil || b.pending == nil || b.startTimer != nil {
		return
	}
	if b.startDelay <= 0 {
		b.start()
		return
	}
	batch := b.pending
	b.startTimer = time.AfterFunc(b.startDelay, func() {
		b.startScheduled(batch)
	})
}

func (b *Observation[T]) startScheduled(batch *observationBatch[T]) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// A stopped timer may already have queued its callback. Do not let that
	// stale callback clear or start the replacement batch's timer.
	if b.closed || b.pending != batch {
		return
	}
	b.startTimer = nil
	b.start()
}

// start runs under mu. The batch owns the worker context until the last
// waiter leaves. No individual waiter can cancel a peer's observation.
func (b *Observation[T]) start() {
	if b.closed || b.active != nil || b.pending == nil {
		return
	}
	batch := b.pending
	b.pending = nil
	b.active = batch
	ctx, cancel := context.WithCancel(context.Background())
	batch.cancel = cancel
	go func() {
		value, err := b.scan(ctx)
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
