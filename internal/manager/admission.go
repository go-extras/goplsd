package manager

import (
	"context"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const indexedProofCohortWait = 100 * time.Millisecond

type admission struct {
	client       string
	bytes        int64
	ready        chan struct{}
	granted      bool
	executing    bool
	released     bool
	lane         *entry
	cohortLane   *entry
	lookupActive bool
}
type permit struct {
	manager *Manager
	request *admission
	once    sync.Once
}

// Admission is bounded before allocating workers. Queued clients rotate in
// round-robin order. A busy keeper does not consume an execution slot or block
// another keeper; requests targeting the same lane retain their queue order.
func (m *Manager) admit(ctx context.Context, client string, bytes int64) (*permit, error) {
	return m.admitLane(ctx, client, bytes, nil)
}

func (m *Manager) admitLane(ctx context.Context, client string, bytes int64, lane *entry) (*permit, error) {
	return m.admitLaneKind(ctx, client, bytes, lane, false)
}

func (m *Manager) admitCohortLane(ctx context.Context, client string, bytes int64, lane *entry) (*permit, error) {
	return m.admitLaneKind(ctx, client, bytes, lane, true)
}

func (m *Manager) admitLaneKind(ctx context.Context, client string, bytes int64, lane *entry, cohort bool) (*permit, error) {
	if err := ctx.Err(); err != nil {
		return nil, requestError(ctx, contract.Identity{}, contract.CodeCancelled, err)
	}
	if client == "" || len(client) > 256 || bytes < 0 {
		return nil, requestError(ctx, contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, nil)
	}
	if m.pending >= m.options.MaxPending || m.clientPending[client] >= m.options.MaxPendingPerClient || bytes > m.options.MaxQueuedBytes-m.queuedBytes {
		m.mu.Unlock()
		return nil, requestError(ctx, contract.Identity{}, contract.CodeOverloaded, nil)
	}
	a := &admission{client: client, bytes: bytes, ready: make(chan struct{}), lane: lane}
	if cohort {
		a.cohortLane = lane
	}
	if len(m.queues[client]) == 0 {
		m.order = append(m.order, client)
	}
	m.queues[client] = append(m.queues[client], a)
	if lane != nil {
		m.laneQueues[lane] = append(m.laneQueues[lane], a)
		if poll := m.indexedPoll; lane.spec.Indexed && poll != nil && poll.shard == lane.spec.ShardKey && !poll.superseded {
			poll.superseded = true
			poll.cancel()
		}
	}
	m.pending++
	m.clientPending[client]++
	m.queuedBytes += bytes
	m.dispatchLocked()
	m.mu.Unlock()
	p := &permit{manager: m, request: a}
	select {
	case <-ctx.Done():
		p.release()
		return nil, requestError(ctx, contract.Identity{}, contract.CodeCancelled, ctx.Err())
	case <-m.ctx.Done():
		p.release()
		return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, nil)
	case <-a.ready:
		if ctx.Err() != nil || m.ctx.Err() != nil {
			p.release()
			return nil, requestError(ctx, contract.Identity{}, contract.CodeStaleGeneration, ctx.Err())
		}
		return p, nil
	}
}

func (m *Manager) dispatchLocked() {
	for m.active < m.options.MaxConcurrent && len(m.order) > 0 {
		granted := false
		for range len(m.order) {
			client := m.order[0]
			m.order = m.order[1:]
			queue := m.queues[client]
			selected := -1
			for index, candidate := range queue {
				if candidate.lane == nil {
					selected = index
				} else {
					if m.laneQueues[candidate.lane][0] != candidate {
						continue
					}
					select {
					case candidate.lane.op <- struct{}{}:
						selected = index
					default:
					}
				}
				if selected >= 0 {
					break
				}
			}
			if selected < 0 {
				if len(queue) > 0 {
					m.order = append(m.order, client)
				} else {
					delete(m.queues, client)
				}
				continue
			}
			a := queue[selected]
			m.dequeueLaneLocked(a)
			queue = append(queue[:selected], queue[selected+1:]...)
			if len(queue) > 0 {
				m.queues[client] = queue
				m.order = append(m.order, client)
			} else {
				delete(m.queues, client)
			}
			a.granted = true
			a.executing = true
			if a.cohortLane != nil {
				a.lookupActive = true
				a.cohortLane.indexedLookups++
				m.signalIndexedLookupsLocked(a.cohortLane)
			}
			m.active++
			close(a.ready)
			granted = true
			break
		}
		if !granted {
			return
		}
	}
}

func (m *Manager) dequeueLaneLocked(a *admission) {
	if a.lane == nil {
		return
	}
	lane := a.lane
	queue := m.laneQueues[a.lane]
	for index, candidate := range queue {
		if candidate == a {
			queue = append(queue[:index], queue[index+1:]...)
			break
		}
	}
	if len(queue) == 0 {
		delete(m.laneQueues, a.lane)
	} else {
		m.laneQueues[a.lane] = queue
	}
	m.signalIndexedLookupsLocked(lane)
}

func (m *Manager) signalIndexedLookupsLocked(e *entry) {
	if e.indexedChanged != nil {
		close(e.indexedChanged)
	}
	e.indexedChanged = make(chan struct{})
}

func (m *Manager) releaseLane(e *entry) {
	<-e.op
	m.mu.Lock()
	m.dispatchLocked()
	m.mu.Unlock()
}

// leaveLane keeps the admitted execution and byte budgets charged while an
// immutable reader works without holding the context's publication lane.
func (p *permit) leaveLane() {
	m, a := p.manager, p.request
	m.mu.Lock()
	defer m.mu.Unlock()
	<-a.lane.op
	a.lane = nil
	m.dispatchLocked()
}

// leaveExecution releases the global execution slot while retaining the
// bounded pending-request and byte budgets. Indexed CallTool readers call this
// before their immutable lookup so peers can reach the same checkout proof;
// snapshot readers retain their slot through the lookup.
func (p *permit) leaveExecution() {
	m, a := p.manager, p.request
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.released || !a.granted || !a.executing {
		return
	}
	a.executing = false
	m.active--
	m.dispatchLocked()
}

func (p *permit) joinCohort(ctx context.Context) error {
	p.leaveExecution()
	m, a := p.manager, p.request
	e := a.cohortLane
	if e == nil {
		return nil
	}
	m.mu.Lock()
	if a.lookupActive {
		a.lookupActive = false
		e.indexedLookups--
		m.signalIndexedLookupsLocked(e)
	}
	var timer *time.Timer
	waiting := false
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if m.entries[e.spec.Key] != e || m.closed || e.ctx.Err() != nil {
			identity := e.identity
			m.mu.Unlock()
			return requestError(ctx, identity, contract.CodeStaleGeneration, nil)
		}
		if err := ctx.Err(); err != nil {
			identity := e.identity
			m.mu.Unlock()
			return requestError(ctx, identity, contract.CodeCancelled, err)
		}
		if e.indexedLookups == 0 && len(m.laneQueues[e]) == 0 {
			if waiting {
				m.indexedCohortJoins++
				e.indexedJoins++
			}
			m.mu.Unlock()
			return nil
		}
		if !waiting {
			waiting = true
			m.indexedCohortWaits++
			e.indexedWaits++
		}
		if timer == nil {
			timer = time.NewTimer(indexedProofCohortWait)
		}
		changed := e.indexedChanged
		m.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-e.ctx.Done():
		case <-changed:
		case <-timer.C:
			m.mu.Lock()
			m.indexedCohortTimeouts++
			e.indexedTimeouts++
			m.mu.Unlock()
			return nil
		}
		m.mu.Lock()
	}
}

func (p *permit) release() {
	p.once.Do(func() {
		m, a := p.manager, p.request
		m.mu.Lock()
		defer m.mu.Unlock()
		a.released = true
		if a.lookupActive {
			a.lookupActive = false
			a.cohortLane.indexedLookups--
			m.signalIndexedLookupsLocked(a.cohortLane)
		}
		m.pending--
		m.queuedBytes -= a.bytes
		m.clientPending[a.client]--
		if m.clientPending[a.client] == 0 {
			delete(m.clientPending, a.client)
		}
		if a.granted {
			if a.executing {
				m.active--
			}
			if a.lane != nil {
				<-a.lane.op
			}
		} else {
			m.dequeueLaneLocked(a)
			queue := m.queues[a.client]
			for i, candidate := range queue {
				if candidate == a {
					queue = append(queue[:i], queue[i+1:]...)
					break
				}
			}
			if len(queue) == 0 {
				delete(m.queues, a.client)
				for i, client := range m.order {
					if client == a.client {
						m.order = append(m.order[:i], m.order[i+1:]...)
						break
					}
				}
			} else {
				m.queues[a.client] = queue
			}
		}
		m.dispatchLocked()
	})
}
