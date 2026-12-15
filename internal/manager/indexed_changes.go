package manager

import (
	"context"

	"github.com/go-extras/goplsd/internal/watch"
)

type indexedPoll struct {
	shard      string
	cancel     context.CancelFunc
	superseded bool
}

// Each indexed entry owns its listener until retirement. A single buffered
// wake per entry and one manager worker bound background work during bursts.
func (m *Manager) startCheckoutHints(e *entry, initial watch.Snapshot) {
	e.hintsDone = make(chan struct{})
	m.workers.Go(func() {
		defer close(e.hintsDone)
		source, err := watch.OpenCheckoutHints(e.ctx, e.spec.Root, initial, e.watchOptions)
		if err != nil {
			if e.ctx.Err() == nil {
				m.countWatchFailure()
			}
			return
		}
		defer func() {
			if err := source.Close(); err != nil {
				m.countWatchFailure()
			}
		}()
		m.mu.Lock()
		e.watchingCheckout = true
		// Opening the hint source is not itself a change. The request path
		// verifies the complete checkout, so only a real event should spend
		// background I/O to publish work before the next request.
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			e.watchingCheckout = false
			m.mu.Unlock()
		}()
		source.Run(e.ctx, func() {
			m.mu.Lock()
			e.checkoutWakeups++
			e.hintPending = true
			m.queueCheckoutHintLocked(e)
			m.mu.Unlock()
		})
		if e.ctx.Err() == nil {
			m.countWatchFailure()
		}
	})
}

type checkoutWake struct {
	key   string
	ready <-chan struct{} // identifies this exact entry without retaining its inventory
}

func (m *Manager) queueCheckoutHintLocked(e *entry) {
	if !e.hintPending || m.entries[e.spec.Key] != e || e.hintQueued || len(e.leases) == 0 {
		return
	}
	select {
	case m.changedCheckouts <- checkoutWake{e.spec.Key, e.ready}:
		e.hintQueued = true
	default:
		// Foreground verification and maintenance cover saturated wakeups.
	}
}

func (m *Manager) refreshChangedCheckout(wake checkoutWake, scan func(context.Context, *entry) (watch.Snapshot, error)) {
	m.mu.Lock()
	e := m.entries[wake.key]
	if e == nil || e.ready != wake.ready {
		m.mu.Unlock()
		return
	}
	e.hintQueued = false
	if m.indexedPoll != nil || !m.canRefreshCheckoutLocked(e) {
		m.mu.Unlock()
		return
	}
	if _, ok := e.session.(SnapshotReconciler); !ok {
		e.hintPending = false
		m.mu.Unlock()
		return
	}
	e.hintPending = false
	identity, revision := e.identity, e.inventory.Revision
	ctx, cancel := context.WithTimeout(e.ctx, m.options.RequestTimeout)
	defer cancel()
	poll := &indexedPoll{shard: e.spec.ShardKey, cancel: cancel}
	m.indexedPoll = poll
	m.mu.Unlock()

	// A spurious or coalesced event must not occupy the request lane.
	// Foreground admission can preempt this observation just like a timer poll.
	next, err := scan(ctx, e)
	m.mu.Lock()
	m.indexedPoll = nil
	if poll.superseded || !m.canRefreshCheckoutLocked(e) {
		// Foreground work may have superseded a different checkout in this
		// shard. Retry at the next maintenance opportunity if still resident.
		e.hintPending = true
		m.mu.Unlock()
		return
	}
	if err != nil || ctx.Err() != nil || next.Revision == revision ||
		e.identity != identity || e.inventory.Revision != revision || !declarationsMatch(e, next) {
		m.mu.Unlock()
		return
	}
	select {
	case e.op <- struct{}{}:
	default:
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	defer m.releaseLane(e)

	// The lane excludes new foreground readers. The old generation remains
	// available until the ordinary publication and delivery checks succeed.
	var reconcile SnapshotReconcile
	if speculative, ok := e.session.(SnapshotSpeculativeReconciler); ok {
		reconcile = speculative.ReconcileSnapshotSpeculative
	}
	// Rebuilding a large successor may outlive one request. The scan had a
	// preemptible request budget, while publication owns the lane and counts
	// toward the same bounded initialization slots as a new snapshot.
	publication, finish := context.WithTimeout(e.ctx, m.options.InitializationTimeout)
	defer finish()
	if m.refreshObserved(publication, e, next, reconcile, nil, false) == nil {
		m.mu.Lock()
		e.observedUpdates++
		m.mu.Unlock()
	}
}

// The caller holds m.mu. Detached immutable readers and delivery pins
// can outlive the request lane and must finish before an eager transition.
func (m *Manager) canRefreshCheckoutLocked(e *entry) bool {
	return !m.closed && m.entries[e.spec.Key] == e && !m.draining[e.spec.ShardKey] &&
		len(e.leases) != 0 && e.active == 0 && m.pending == 0 && len(e.op) == 0
}

func (m *Manager) observeChanges() {
	// Limit competing work to one refresh across the entire manager. The
	// maintenance timer still handles expiry and missed notifications.
	for {
		select {
		case <-m.ctx.Done():
			return
		case e := <-m.changedCheckouts:
			m.refreshChangedCheckout(e, m.scan)
		}
	}
}
