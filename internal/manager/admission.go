package manager

import (
	"context"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
)

type admission struct {
	client   string
	bytes    int64
	ready    chan struct{}
	granted  bool
	released bool
}
type permit struct {
	manager *Manager
	request *admission
	once    sync.Once
}

// Admission is bounded before allocating workers. Queued clients rotate in
// round-robin order; each client's own queue remains FIFO.
func (m *Manager) admit(ctx context.Context, client string, bytes int64) (*permit, error) {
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
	a := &admission{client: client, bytes: bytes, ready: make(chan struct{})}
	if len(m.queues[client]) == 0 {
		m.order = append(m.order, client)
	}
	m.queues[client] = append(m.queues[client], a)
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
		client := m.order[0]
		m.order = m.order[1:]
		queue := m.queues[client]
		if len(queue) == 0 {
			delete(m.queues, client)
			continue
		}
		a := queue[0]
		queue = queue[1:]
		if len(queue) > 0 {
			m.queues[client] = queue
			m.order = append(m.order, client)
		} else {
			delete(m.queues, client)
		}
		if a.released {
			continue
		}
		a.granted = true
		m.active++
		close(a.ready)
	}
}

func (p *permit) release() {
	p.once.Do(func() {
		m, a := p.manager, p.request
		m.mu.Lock()
		defer m.mu.Unlock()
		a.released = true
		m.pending--
		m.queuedBytes -= a.bytes
		m.clientPending[a.client]--
		if m.clientPending[a.client] == 0 {
			delete(m.clientPending, a.client)
		}
		if a.granted {
			m.active--
		} else {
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
