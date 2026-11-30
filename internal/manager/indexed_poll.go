package manager

import (
	"context"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type indexedPoll struct {
	shard      string
	cancel     context.CancelFunc
	superseded bool
}

// Index lookups independently verify inputs before delivery. A background
// inventory only updates readiness and never owns the request lane. Foreground
// demand in the same shard cancels it to free the shared observation worker.
func (m *Manager) pollIndexed(e *entry) {
	m.mu.Lock()
	session := e.session
	if m.closed || m.indexedPoll != nil || m.pending != 0 || m.entries[e.spec.Key] != e || session == nil || !e.fresh || len(e.op) != 0 {
		m.mu.Unlock()
		return
	}
	identity, revision := e.identity, e.inventory.Revision
	ctx, cancel := context.WithTimeout(e.ctx, m.options.RequestTimeout)
	defer cancel()
	poll := &indexedPoll{shard: e.spec.ShardKey, cancel: cancel}
	m.indexedPoll = poll
	m.mu.Unlock()

	snapshot, err := watch.Scan(ctx, e.watchOptions)
	current := false
	if err == nil {
		current, err = snapshotCurrent(ctx, session)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.indexedPoll = nil
	// Discard a superseded observation even if I/O completed after cancellation.
	if poll.superseded || m.entries[e.spec.Key] != e || e.identity != identity {
		return
	}
	select {
	case <-session.Done():
		err = requestError(ctx, identity, contract.CodeBackendFailure, session.Err())
	default:
		if err == nil && ctx.Err() != nil {
			err = requestError(ctx, identity, contract.CodeTimeout, ctx.Err())
		}
	}
	if err != nil {
		m.freshnessFailures++
		e.failure = err
	}
	if err != nil || snapshot.Revision != revision || !current {
		e.fresh = false
		e.state = "degraded"
	}
}
