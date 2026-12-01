package manager

import (
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

// IndexedReadRegistration records when a request for one published generation
// entered routing. It does not start I/O or reserve a worker or scan result.
type IndexedReadRegistration struct {
	lease    *Lease
	identity contract.Identity
	sequence uint64
	at       time.Time
}

// RegisterIndexedRead observes the current binding before route validation.
// The result is usable only after routing and admission succeed and both the
// generation and revision sequence still match.
func (l *Lease) RegisterIndexedRead(minSequence uint64) IndexedReadRegistration {
	m, e := l.manager, l.entry
	m.mu.Lock()
	defer m.mu.Unlock()
	if !e.spec.Indexed || !e.fresh || e.sequence < minSequence || e.session == nil ||
		m.entries[e.spec.Key] != e || m.closed || m.draining[e.spec.ShardKey] || l.ctx.Err() != nil ||
		e.session.Identity() != e.identity {
		return IndexedReadRegistration{}
	}
	return IndexedReadRegistration{lease: l, identity: e.identity, sequence: e.sequence, at: time.Now()}
}

func (r IndexedReadRegistration) forRequest(lease *Lease, metadata Metadata) time.Time {
	if r.lease != lease || r.identity != metadata.Identity || r.sequence != metadata.Sequence {
		return time.Time{}
	}
	return r.at
}
