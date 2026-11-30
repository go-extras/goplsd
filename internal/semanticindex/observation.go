package semanticindex

import (
	"context"
	"sync"
)

type observationBatch struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	current bool
	err     error
}

// observationBatcher takes one observation for the callers registered before
// it starts. Arrivals during a scan wait for the next scan, even if the active
// scan hasn't reached their files. A queued or completed scan is never cached
// as evidence for a later call.
type observationBatcher struct {
	mu      sync.Mutex
	active  *observationBatch
	pending *observationBatch
}

func (b *observationBatcher) observe(ctx context.Context, scan func(context.Context) (bool, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	b.mu.Lock()
	if b.pending == nil {
		b.pending = &observationBatch{done: make(chan struct{})}
	}
	batch := b.pending
	batch.waiters++
	b.start(scan)
	b.mu.Unlock()
	defer b.leave(batch)
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-batch.done:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return batch.current, batch.err
	}
}

func (b *observationBatcher) leave(batch *observationBatch) {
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
func (b *observationBatcher) start(scan func(context.Context) (bool, error)) {
	if b.active != nil || b.pending == nil {
		return
	}
	batch := b.pending
	b.pending = nil
	b.active = batch
	ctx, cancel := context.WithCancel(context.Background())
	batch.cancel = cancel
	go func() {
		current, err := scan(ctx)
		cancel()
		b.mu.Lock()
		batch.current, batch.err = current, err
		close(batch.done)
		b.active = nil
		b.start(scan)
		b.mu.Unlock()
	}()
}
