package semanticindex

import (
	"context"
	"errors"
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
// Pending is a gauge: the artifacts and package graphs queued or being
// written now, a graph counting as one. Failed counts the artifacts the
// writer did not save, once per attempt, so an artifact retried and then
// saved counts in both Failed and Saved. Stats reports one state of all
// counters, so whenever Pending is zero, Saved+Failed+Dropped-Retried is
// the number of artifacts the persister was given. Discarded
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
	// GraphsSaved and GraphsFailed count package graphs written for the
	// next lifetime's first discovery; see discoverFromStoredGraph.
	GraphsSaved  int64 `json:"graphsSaved"`
	GraphsFailed int64 `json:"graphsFailed"`
	// Retried counts artifacts the writer committed again after the store
	// refused them; RetryDropped counts refused artifacts it did not keep
	// for that because it already kept persistRetryArtifacts; RetryReleased
	// counts refused artifacts it released, or did not keep, because the
	// engine that saved them closed. Each refusal other than Close's counts
	// once in Failed and ends in one of Retried, RetryDropped, and
	// RetryReleased, unless its artifact is still kept.
	Retried       int64 `json:"retried"`
	RetryDropped  int64 `json:"retryDropped"`
	RetryReleased int64 `json:"retryReleased"`
}

// The bounds of one SaveArtifacts call and of the artifacts kept for a
// retry. A corpus's first load is one batch: 3197 artifacts and about
// 216 MB on Ptah, about 68 KB each, so both chunk bounds take effect at
// about the same size and that batch needs about 13 commits. The writer
// holds at most one chunk of payloads and the payload after it, and a
// commit adds about one chunk to the SQLite WAL. The retry bound covers that whole first load; it keeps
// pointers to artifacts that an engine normally still retains, and releases
// them when that engine closes.
const (
	persistChunkBytes     = 16 << 20
	persistChunkArtifacts = 256
	persistRetryArtifacts = 4096
)

// persistLimits holds the bounds above; tests lower them.
type persistLimits struct {
	chunkBytes, chunkArtifacts, retryArtifacts int
}

// Persister restores package artifacts from a store when an engine misses
// them in memory, and saves the artifacts an engine type-checked. Saving
// runs on one goroutine owned by the persister, so a build never waits for
// the store. One persister may serve several engines.
//
// The writer commits a batch in chunks, so the store accepts the chunks
// that fit when it lacks room for the whole batch. It keeps the artifacts
// of a refused chunk and commits them once more after a later commit
// succeeds, unless the engine that saved them closes first; see retention
// and forget.
//
// A restored artifact is used only under the key that the engine computed
// from the current verified inputs, so the store never decides freshness.
// Any store or payload error makes the engine type-check the package.
type Persister struct {
	store  ArtifactStore
	limits persistLimits
	// ctx bounds background writes; Close cancels it after its deadline.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	closed bool
	queue  chan persistJob
	// wake tells the writer that an engine closed; see forget.
	wake chan struct{}

	// statsMu guards stats. Every change is one step under it, and none is
	// held across a store call, so save never waits for the store and Stats
	// never shows a retry counted without its outcome, or Pending at zero
	// before the outcomes of the work it covered.
	statsMu sync.Mutex
	stats   PersisterStats
}

// persistOwner identifies the engine that saved an artifact, so the writer
// can release the artifacts it keeps for a retry once that engine closes.
// Each engine allocates its own, so its address tells engines apart and a
// kept artifact does not keep its engine alive. Only the engine sets closed.
type persistOwner struct {
	closed atomic.Bool
}

// ownedArtifact is an artifact and the engine that saved it.
type ownedArtifact struct {
	*artifact
	owner *persistOwner
}

// persistJob is one engine's batch of artifacts or one package graph.
type persistJob struct {
	owner    *persistOwner
	batch    []*artifact
	graphKey string
	graph    []byte
}

// NewPersister starts a persister whose queue holds up to depth batches.
// A batch that does not fit is dropped and counted; its packages are
// type-checked again after the next restart.
func NewPersister(store ArtifactStore, depth int) *Persister {
	return newPersister(store, depth, persistLimits{chunkBytes: persistChunkBytes,
		chunkArtifacts: persistChunkArtifacts, retryArtifacts: persistRetryArtifacts})
}

func newPersister(store ArtifactStore, depth int, limits persistLimits) *Persister {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Persister{store: store, limits: limits, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		queue: make(chan persistJob, max(depth, 1)), wake: make(chan struct{}, 1)}
	go p.run()
	return p
}

func (p *Persister) run() {
	defer close(p.done)
	defer p.cancel()
	// kept belongs to this goroutine. Artifacts it still holds when the
	// writer stops were counted as failed when the store refused them; the
	// ones of closed engines are counted as released too, so the count does
	// not depend on whether the writer took a wake signal before it stopped.
	var kept retention
	for {
		select {
		case job, ok := <-p.queue:
			if !ok {
				p.releaseClosed(&kept)
				return
			}
			p.handle(job, &kept)
		case <-p.wake:
			p.releaseClosed(&kept)
		}
	}
}

// count applies one change to the counters under statsMu.
func (p *Persister) count(change func(*PersisterStats)) {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	change(&p.stats)
}

// releaseClosed releases the kept artifacts of closed engines.
func (p *Persister) releaseClosed(kept *retention) {
	if released := kept.release(); released > 0 {
		p.count(func(s *PersisterStats) { s.RetryReleased += int64(released) })
	}
}

// handle writes one job and then the retries that its successful commits
// made due.
func (p *Persister) handle(job persistJob, kept *retention) {
	if job.graph != nil {
		p.writeGraph(job.graphKey, job.graph)
		p.count(func(s *PersisterStats) { s.Pending-- })
		return
	}
	batch := make([]ownedArtifact, len(job.batch))
	for i, value := range job.batch {
		batch[i] = ownedArtifact{artifact: value, owner: job.owner}
	}
	p.write(batch, kept)
	written := len(batch)
	for {
		// An engine that closed while the writer was busy loses its kept
		// artifacts before they are retried.
		released := kept.release()
		retry := kept.take(p.ctx)
		p.count(func(s *PersisterStats) {
			s.RetryReleased += int64(released)
			// A retry is pending before the work it follows stops being
			// pending, so the gauge reaches zero only when the writer idles.
			s.Pending += int64(len(retry) - written)
			s.Retried += int64(len(retry))
		})
		if len(retry) == 0 {
			return
		}
		p.write(retry, kept)
		written = len(retry)
	}
}

// retention keeps the artifacts of chunks the store refused for a reason
// other than Close, at most limits.retryArtifacts of them. The artifacts
// are immutable, so the writer keeps them rather than their payloads and
// encodes them again for the retry. An artifact is retried once after a
// commit that succeeded after its own commit failed, so a store that keeps
// refusing costs no repeated work, and every retry follows a success,
// which saves at least one artifact. The artifacts of an engine that
// closed are released instead: that engine no longer holds them, and its
// packages are type-checked again after the next restart.
type retention struct {
	artifacts []ownedArtifact
	// due counts the leading artifacts kept before the latest successful
	// commit.
	due int
}

// keep adds the artifacts of engines that have not closed, up to limit. It
// returns how many belonged to a closed engine and how many did not fit.
func (r *retention) keep(artifacts []ownedArtifact, limit int) (released, dropped int) {
	for _, value := range artifacts {
		switch {
		case value.owner.closed.Load():
			released++
		case len(r.artifacts) < limit:
			r.artifacts = append(r.artifacts, value)
		default:
			dropped++
		}
	}
	return released, dropped
}

// release removes the artifacts of closed engines and returns how many.
// The rest keep their order and whether they are due.
func (r *retention) release() int {
	live, due := r.artifacts[:0], 0
	for i, value := range r.artifacts {
		if value.owner.closed.Load() {
			continue
		}
		if i < r.due {
			due++
		}
		live = append(live, value)
	}
	released := len(r.artifacts) - len(live)
	// The array behind live must not keep the released artifacts alive.
	clear(r.artifacts[len(live):])
	if len(live) == 0 {
		live = nil
	}
	r.artifacts, r.due = live, due
	return released
}

// succeeded records a successful commit.
func (r *retention) succeeded() {
	r.due = len(r.artifacts)
}

// take removes and returns the artifacts due for a retry, or nil once ctx
// has ended.
func (r *retention) take(ctx context.Context) []ownedArtifact {
	if r.due == 0 || ctx.Err() != nil {
		return nil
	}
	retry, rest := r.artifacts[:r.due:r.due], r.artifacts[r.due:]
	r.artifacts, r.due = append([]ownedArtifact(nil), rest...), 0
	return retry
}

// writeGraph replaces the package graph stored under key. A store keeps the
// payload a key already has, so the old graph is removed first; one that
// the store must keep fails the write.
func (p *Persister) writeGraph(key string, graph []byte) {
	if p.ctx.Err() != nil {
		p.count(func(s *PersisterStats) { s.GraphsFailed++ })
		return
	}
	started := time.Now()
	discarded, err := p.store.DiscardArtifact(p.ctx, key)
	if err == nil && !discarded {
		var kept bool
		if _, kept, err = p.store.LoadArtifact(p.ctx, key); err == nil && kept {
			err = errKeptGraph
		}
	}
	if err == nil {
		err = p.store.SaveArtifacts(p.ctx, map[string][]byte{key: graph})
	}
	elapsed := time.Since(started)
	p.count(func(s *PersisterStats) {
		s.WriteNanos += int64(elapsed)
		if err != nil {
			s.GraphsFailed++
		} else {
			s.GraphsSaved++
		}
	})
}

// chunk holds the payloads of one commit and the artifacts they encode.
type chunk struct {
	artifacts []ownedArtifact
	payloads  map[string][]byte
	size      int
}

func (c *chunk) add(value ownedArtifact, data []byte) {
	if c.payloads == nil {
		c.payloads = make(map[string][]byte)
	}
	c.artifacts = append(c.artifacts, value)
	c.payloads[value.key] = data
	c.size += len(data)
}

func (c *chunk) reset() {
	c.artifacts, c.size = c.artifacts[:0], 0
	clear(c.payloads)
}

// write encodes and commits batch in chunks of at most
// limits.chunkArtifacts artifacts and limits.chunkBytes payload bytes, a
// larger payload alone. It encodes a payload, commits the chunk that the
// payload would overflow, and goes on, so it never holds more than one
// chunk and the next payload. It counts each artifact as saved or failed.
func (p *Persister) write(batch []ownedArtifact, kept *retention) {
	var current chunk
	for i, value := range batch {
		// After Close cancels, stop before the next payload rather than
		// encoding the rest of a large batch.
		if p.ctx.Err() != nil {
			failed := int64(len(current.artifacts) + len(batch) - i)
			p.count(func(s *PersisterStats) { s.Failed += failed })
			return
		}
		started := time.Now()
		data, err := encodeArtifact(value.artifact)
		elapsed := time.Since(started)
		p.count(func(s *PersisterStats) {
			s.EncodeNanos += int64(elapsed)
			if err != nil {
				s.Failed++
			}
		})
		if err != nil {
			continue
		}
		if len(current.artifacts) > 0 && current.size+len(data) > p.limits.chunkBytes {
			p.commit(&current, kept)
		}
		current.add(value, data)
		if len(current.artifacts) >= p.limits.chunkArtifacts || current.size >= p.limits.chunkBytes {
			p.commit(&current, kept)
		}
	}
	if len(current.artifacts) > 0 {
		p.commit(&current, kept)
	}
}

// commit saves c with one SaveArtifacts call and empties it. When the store
// refuses c for a reason other than Close, kept takes c's artifacts whose
// engine has not closed.
func (p *Persister) commit(c *chunk, kept *retention) {
	defer c.reset()
	n := int64(len(c.artifacts))
	if p.ctx.Err() != nil {
		p.count(func(s *PersisterStats) { s.Failed += n })
		return
	}
	started := time.Now()
	err := p.store.SaveArtifacts(p.ctx, c.payloads)
	elapsed := time.Since(started)
	var released, dropped int
	switch {
	case err == nil:
		kept.succeeded()
	case p.ctx.Err() == nil:
		released, dropped = kept.keep(c.artifacts, p.limits.retryArtifacts)
	}
	p.count(func(s *PersisterStats) {
		s.WriteNanos += int64(elapsed)
		if err == nil {
			s.Saved += n
		} else {
			s.Failed += n
		}
		s.RetryReleased += int64(released)
		s.RetryDropped += int64(dropped)
	})
}

// save queues the artifacts that owner's engine checked without blocking.
// The artifacts are immutable once published, so encoding them later races
// with no reader.
func (p *Persister) save(owner *persistOwner, batch []*artifact) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := int64(len(batch))
	if p.closed {
		p.count(func(s *PersisterStats) { s.Dropped += n })
		return
	}
	// Counted before the send, so the writer never takes the gauge below
	// zero.
	p.count(func(s *PersisterStats) { s.Pending += n })
	select {
	case p.queue <- persistJob{owner: owner, batch: batch}:
	default:
		p.count(func(s *PersisterStats) { s.Pending -= n; s.Dropped += n })
	}
}

// saveGraph queues a package graph without blocking. A graph that does not
// fit is dropped: the next lifetime's first discovery only waits for go
// list as it does without one.
func (p *Persister) saveGraph(key string, graph []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		p.count(func(s *PersisterStats) { s.GraphsFailed++ })
		return
	}
	p.count(func(s *PersisterStats) { s.Pending++ })
	select {
	case p.queue <- persistJob{graphKey: key, graph: graph}:
	default:
		p.count(func(s *PersisterStats) { s.Pending--; s.GraphsFailed++ })
	}
}

// forget marks owner's engine closed, so the writer releases the artifacts
// it keeps for that engine's retry and keeps none of its later refusals;
// their packages are type-checked again after the next restart. A batch
// already queued or being written is still saved.
//
// forget never waits for the writer, and it needs no room in the queue:
// the writer reads the mark itself, before every retry it takes and
// whenever it takes the wake signal. The signal holds one value, so a send
// that finds it full is covered by the signal already there, and after
// Close no writer is left to need it.
func (p *Persister) forget(owner *persistOwner) {
	owner.closed.Store(true)
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

var errKeptGraph = errors.New("the store keeps an older package graph")

// loadGraph returns the package graph stored under key, or nil.
func (p *Persister) loadGraph(ctx context.Context, key string) []byte {
	data, found, err := p.store.LoadArtifact(ctx, key)
	if err != nil || !found {
		return nil
	}
	return data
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
			p.count(func(s *PersisterStats) { s.Discarded++ })
		}
		return nil
	}
	stats.StoreHits++
	return result
}

// Stats reports the background saves so far, all counters from one state.
func (p *Persister) Stats() PersisterStats {
	p.statsMu.Lock()
	defer p.statsMu.Unlock()
	return p.stats
}

// Close stops accepting artifacts and waits until the queued ones are
// saved. When ctx ends first, it cancels the remaining writes, waits for the
// writer to stop, and returns ctx's error. Artifacts kept for a retry that
// no later commit triggered are not tried again; they stay counted as
// failed, and those of closed engines as released. Close does not wait for
// engines to close. The caller closes the store afterwards.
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
