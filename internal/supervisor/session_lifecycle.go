package supervisor

import (
	"context"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

// reserveProcess counts every attempted native connection, including editors,
// against a process-lifetime cache budget. The reservation also pins startup so
// an idle reaper cannot close a process between acquisition and publication.
func (p *Pool) reserveProcess(ctx context.Context, spec SessionSpec) (*process, func(), error) {
	for range 2 {
		proc, err := p.acquireProcess(ctx, spec)
		if err != nil {
			return nil, nil, err
		}
		p.mu.Lock()
		e := p.entries[spec.ShardKey]
		if p.closed || p.upgrading || e == nil || e.process != proc || e.draining {
			p.mu.Unlock()
			return nil, nil, failure(contract.CodeNotReady, spec.Identity, nil)
		}
		proc.mu.Lock()
		if proc.closing {
			proc.mu.Unlock()
			p.mu.Unlock()
			return nil, nil, failure(contract.CodeNotReady, spec.Identity, nil)
		}
		limit := p.options.MaxSessionsPerShard
		if limit == 0 {
			limit = 100
		}
		if proc.uses >= limit {
			if proc.activeLocked() != 0 {
				proc.mu.Unlock()
				p.mu.Unlock()
				return nil, nil, failure(contract.CodeResourceExhausted, spec.Identity, nil)
			}
			proc.closing = true
			p.beginSessionDrainLocked(spec.ShardKey, e)
			done := e.drained
			proc.mu.Unlock()
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-done:
				if e.drainErr != nil {
					return nil, nil, e.drainErr
				}
			}
			continue
		}
		proc.uses++
		proc.pending++
		proc.idleAt = time.Time{}
		proc.mu.Unlock()
		p.mu.Unlock()
		var once sync.Once
		release := func() {
			once.Do(func() {
				proc.mu.Lock()
				proc.pending--
				proc.markIdleLocked(time.Now())
				proc.mu.Unlock()
			})
		}
		return proc, release, nil
	}
	return nil, nil, failure(contract.CodeNotReady, spec.Identity, nil)
}

func (p *process) activeLocked() int { return len(p.sessions) + len(p.editors) + p.pending }

func (p *process) markIdleLocked(now time.Time) {
	if p.activeLocked() == 0 && p.idleAt.IsZero() {
		p.idleAt = now
	}
}

// p.mu is held by the caller. Session admission and the idle decision use the
// same pool/process lock order, so live editors and pending opens are pins.
func (p *Pool) beginSessionDrainLocked(shard string, e *entry) {
	if e.draining {
		return
	}
	e.draining = true
	e.drained = make(chan struct{})
	p.wg.Add(1)
	// #nosec G118 -- The pool owns this bounded drain and joins it before releasing the process slot.
	go p.drain(shard, e)
}

func (p *Pool) maintainSessions() {
	defer p.wg.Done()
	interval := max(time.Millisecond, min(time.Second, p.options.IdleTTL/4))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case now := <-ticker.C:
			p.expireIdle(now)
		}
	}
}

func (p *Pool) expireIdle(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.upgrading {
		return
	}
	for shard, e := range p.entries {
		if e.draining || e.process == nil || !channelClosed(e.ready) {
			continue
		}
		proc := e.process
		proc.mu.Lock()
		if !proc.closing && proc.activeLocked() == 0 && !proc.idleAt.IsZero() && now.Sub(proc.idleAt) >= p.options.IdleTTL {
			proc.closing = true
			p.beginSessionDrainLocked(shard, e)
		}
		proc.mu.Unlock()
	}
}
