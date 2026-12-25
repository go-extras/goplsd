package manager

import (
	"context"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

type deliveryPin struct {
	manager  *Manager
	entry    *entry
	clientID string
	cancel   context.CancelFunc
	once     sync.Once
	mu       sync.Mutex
	released bool
	stops    []func() bool
}

// PinDelivery transfers a validated result to a bounded transport write. The
// returned context preserves the request deadline but not handler-return
// cancellation; transport cancellation must call release. Lease retirement and
// deadline expiry cancel the delivery context. Release only after the actual
// write completes, or after the transport has definitively abandoned that write.
func (l *Lease) PinDelivery(parent context.Context, metadata Metadata) (context.Context, func(), error) {
	m, e := l.manager, l.entry
	if err := parent.Err(); err != nil {
		return nil, nil, requestError(parent, metadata.Identity, contract.CodeCancelled, err)
	}
	deadline, ok := parent.Deadline()
	if !ok {
		deadline = time.Now().Add(m.options.RequestTimeout)
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(parent), deadline)
	pin := &deliveryPin{manager: m, entry: e, clientID: l.clientID, cancel: cancel}
	m.mu.Lock()
	code := contract.Code("")
	switch {
	case m.closed || m.entries[e.spec.Key] != e || e.identity != metadata.Identity || l.ctx.Err() != nil:
		code = contract.CodeStaleGeneration
	case !e.fresh || e.inventory.Revision != metadata.Revision || e.sequence != metadata.Sequence || m.draining[e.spec.ShardKey]:
		code = contract.CodeNotReady
	case metadata.ProfileKey != e.spec.ProfileKey || metadata.OriginClient != l.clientID:
		code = contract.CodeConflict
	case m.deliveries >= m.options.MaxPending || m.clientDeliveries[l.clientID] >= m.options.MaxPendingPerClient:
		code = contract.CodeOverloaded
	}
	if code != "" || ctx.Err() != nil {
		m.mu.Unlock()
		err := requestError(ctx, metadata.Identity, code, ctx.Err())
		cancel()
		return nil, nil, err
	}
	e.deliveries[pin] = struct{}{}
	e.active++
	m.deliveries++
	m.clientDeliveries[l.clientID]++
	m.mu.Unlock()
	// Cancellation wakes the transport; only its joined write completion may
	// release the resource pin. A timer firing is not proof that output stopped.
	pin.addStop(context.AfterFunc(l.ctx, cancel))
	return ctx, pin.release, nil
}

func (p *deliveryPin) addStop(stop func() bool) {
	p.mu.Lock()
	if !p.released {
		p.stops = append(p.stops, stop)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	stop()
}

func (p *deliveryPin) release() {
	p.once.Do(func() {
		p.mu.Lock()
		p.released = true
		stops := p.stops
		p.stops = nil
		p.mu.Unlock()
		for _, stop := range stops {
			stop()
		}
		p.cancel()
		m, e := p.manager, p.entry
		m.mu.Lock()
		delete(e.deliveries, p)
		e.active--
		e.use(m.now(), false)
		m.deliveries--
		m.clientDeliveries[p.clientID]--
		if m.clientDeliveries[p.clientID] == 0 {
			delete(m.clientDeliveries, p.clientID)
		}
		close(e.deliveryChanged)
		e.deliveryChanged = make(chan struct{})
		m.finishRetirementLocked(e)
		m.mu.Unlock()
	})
}

func (m *Manager) waitDeliveries(ctx context.Context, e *entry) error {
	for {
		m.mu.Lock()
		pending, changed, identity := len(e.deliveries), e.deliveryChanged, e.identity
		m.mu.Unlock()
		if pending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return requestError(ctx, identity, contract.CodeTimeout, ctx.Err())
		case <-changed:
		}
	}
}
