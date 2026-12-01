package watch

import (
	"context"
	"sync"
	"time"
)

type observationBatch[T any] struct {
	done    chan struct{}
	started time.Time
	waiters int
	cancel  context.CancelFunc
	value   T
	err     error
}

// Observation takes one observation for the callers registered before
// it starts. Arrivals registered during a scan wait for the next scan, even
// if the active scan has not reached their files. A completed scan cannot
// serve a new observer.
type Observation[T any] struct {
	mu      sync.Mutex
	scan    func(context.Context) (T, error)
	cleanup func()
	active  *observationBatch[T]
	pending *observationBatch[T]
	closed  bool
	once    sync.Once
}

func NewObservation[T any](scan func(context.Context) (T, error)) *Observation[T] {
	return &Observation[T]{scan: scan}
}

func newObservationWithCleanup[T any](scan func(context.Context) (T, error), cleanup func()) *Observation[T] {
	return &Observation[T]{scan: scan, cleanup: cleanup}
}

func (b *Observation[T]) Observe(ctx context.Context) (T, error) {
	return b.ObserveRegistered(ctx, time.Time{})
}

// ObserveRegistered can join a live scan if the request registered before it
// started. A zero registration joins only a future scan. The caller must bind
// a nonzero registration to the same authority it validated at admission.
func (b *Observation[T]) ObserveRegistered(ctx context.Context, registeredAt time.Time) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return zero, context.Canceled
	}
	batch := b.active
	if registeredAt.IsZero() || batch == nil || batch.waiters == 0 || !registeredAt.Before(batch.started) {
		if b.pending == nil {
			b.pending = &observationBatch[T]{done: make(chan struct{})}
		}
		batch = b.pending
	}
	batch.waiters++
	b.start()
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
	}
	if b.active == batch {
		batch.cancel()
	}
}

// start runs under mu. The batch owns the worker context until the last
// waiter leaves. No individual waiter can cancel a peer's observation.
func (b *Observation[T]) start() {
	if b.active != nil || b.pending == nil {
		return
	}
	batch := b.pending
	b.pending = nil
	b.active = batch
	ctx, cancel := context.WithCancel(context.Background())
	batch.cancel = cancel
	batch.started = time.Now()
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
