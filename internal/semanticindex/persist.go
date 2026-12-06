package semanticindex

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// ArtifactStore keeps encoded package artifacts across daemon lifetimes.
// internal/artifactstore provides one; it must keep a separate namespace for
// every goplsd build, because an artifact key does not cover the build that
// extracted the facts.
type ArtifactStore interface {
	// LoadArtifact returns the payload stored under key. found is false when
	// the store has none.
	LoadArtifact(ctx context.Context, key string) (payload []byte, found bool, err error)
	// SaveArtifacts commits payloads by key. A key the store already holds
	// keeps its payload. The store must not retain the map after it returns.
	SaveArtifacts(ctx context.Context, payloads map[string][]byte) error
	// DiscardArtifact removes the payload stored under key, so a later save
	// can store it again, and reports whether it did. A store may keep a
	// payload it must not remove.
	DiscardArtifact(ctx context.Context, key string) (bool, error)
}

// PersisterStats counts background saves since the persister started.
// Pending is a gauge: the artifacts queued or being written now. Discarded
// counts damaged payloads removed so that the rebuilt package's save
// replaces them.
// EncodeNanos and WriteNanos add up the writer's time encoding payloads and
// in SaveArtifacts, so they tell whether a slow save is the format's or the
// store's cost; WriteNanos grows only when a store call returns.
type PersisterStats struct {
	Saved       int64 `json:"saved"`
	Dropped     int64 `json:"dropped"`
	Failed      int64 `json:"failed"`
	Pending     int64 `json:"pending"`
	EncodeNanos int64 `json:"encodeNanos"`
	WriteNanos  int64 `json:"writeNanos"`
	Discarded   int64 `json:"discarded"`
}

// Persister restores package artifacts from a store when an engine misses
// them in memory, and saves the artifacts an engine type-checked. Saving
// runs on one goroutine owned by the persister, so a build never waits for
// the store. One persister may serve several engines.
//
// A restored artifact is used only under the key that the engine computed
// from the current verified inputs, so the store never decides freshness.
// Any store or payload error makes the engine type-check the package.
type Persister struct {
	store ArtifactStore
	// ctx bounds background writes; Close cancels it after its deadline.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	closed bool
	queue  chan []*artifact

	saved, dropped, failed, pending, discarded atomic.Int64
	encodeNanos, writeNanos                    atomic.Int64
}

// NewPersister starts a persister whose queue holds up to depth batches.
// A batch that does not fit is dropped and counted; its packages are
// type-checked again after the next restart.
func NewPersister(store ArtifactStore, depth int) *Persister {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Persister{store: store, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		queue: make(chan []*artifact, max(depth, 1))}
	go p.run()
	return p
}

func (p *Persister) run() {
	defer close(p.done)
	defer p.cancel()
	for batch := range p.queue {
		p.write(batch)
		p.pending.Add(-int64(len(batch)))
	}
}

// write encodes and commits one batch, counting each artifact as saved or
// failed.
func (p *Persister) write(batch []*artifact) {
	if p.ctx.Err() != nil {
		p.failed.Add(int64(len(batch)))
		return
	}
	payloads := make(map[string][]byte, len(batch))
	unencoded := 0
	for _, value := range batch {
		// After Close cancels, stop before the next payload rather than
		// encoding the rest of a large batch.
		if p.ctx.Err() != nil {
			break
		}
		started := time.Now()
		data, err := encodeArtifact(value)
		p.encodeNanos.Add(int64(time.Since(started)))
		if err != nil {
			p.failed.Add(1)
			unencoded++
			continue
		}
		payloads[value.key] = data
	}
	if p.ctx.Err() != nil {
		p.failed.Add(int64(len(batch) - unencoded))
		return
	}
	started := time.Now()
	err := p.store.SaveArtifacts(p.ctx, payloads)
	p.writeNanos.Add(int64(time.Since(started)))
	if err != nil {
		p.failed.Add(int64(len(payloads)))
		return
	}
	p.saved.Add(int64(len(payloads)))
}

// save queues artifacts without blocking. The artifacts are immutable once
// published, so encoding them later races with no reader.
func (p *Persister) save(batch []*artifact) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		p.dropped.Add(int64(len(batch)))
		return
	}
	// Counted before the send, so the writer never takes the gauge below
	// zero.
	p.pending.Add(int64(len(batch)))
	select {
	case p.queue <- batch:
	default:
		p.pending.Add(-int64(len(batch)))
		p.dropped.Add(int64(len(batch)))
	}
}

// restore returns the stored artifact for key, or nil after a miss or any
// error.
func (p *Persister) restore(ctx context.Context, key string, stats *Work) *artifact {
	start := time.Now()
	defer stats.elapsed("store-restore", start)
	data, found, err := p.store.LoadArtifact(ctx, key)
	switch {
	case err != nil:
		stats.StoreErrors++
		return nil
	case !found:
		stats.StoreMisses++
		return nil
	}
	result, err := decodeArtifact(data, key)
	if err != nil || result.compilerExport != "" {
		// The engine never saves compiler export references.
		stats.StoreErrors++
		// A save keeps the payload a key already has, so a damaged one would
		// fail on every restart. Removing it lets the rebuilt package's save
		// store it again; if that fails, the next restart tries again.
		if discarded, err := p.store.DiscardArtifact(ctx, key); err == nil && discarded {
			p.discarded.Add(1)
		}
		return nil
	}
	stats.StoreHits++
	return result
}

// Stats reports the background saves so far.
func (p *Persister) Stats() PersisterStats {
	return PersisterStats{Saved: p.saved.Load(), Dropped: p.dropped.Load(), Failed: p.failed.Load(),
		Pending: p.pending.Load(), EncodeNanos: p.encodeNanos.Load(), WriteNanos: p.writeNanos.Load(),
		Discarded: p.discarded.Load()}
}

// Close stops accepting artifacts and waits until the queued ones are
// saved. When ctx ends first, it cancels the remaining writes, waits for the
// writer to stop, and returns ctx's error. The caller closes the store
// afterwards.
func (p *Persister) Close(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.queue)
	}
	p.mu.Unlock()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		p.cancel()
		<-p.done
		return ctx.Err()
	}
}
