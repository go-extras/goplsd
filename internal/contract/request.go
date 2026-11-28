package contract

import (
	"context"
	"errors"
)

// Stage identifies where a request spent its single end-to-end budget.
type Stage string

const (
	StageQueued       Stage = "queued"
	StageInitializing Stage = "initializing"
	StageRefreshing   Stage = "refreshing"
	StageBackend      Stage = "backend"
	StageDelivery     Stage = "delivery"
	StageDone         Stage = "done"
)

// CancellationCapability is supplied by the versioned transport adapter.
type CancellationCapability string

const (
	CancellationUnknown     CancellationCapability = "unknown"
	CancellationSupported   CancellationCapability = "supported"
	CancellationUnsupported CancellationCapability = "unsupported"
)

// Cancellation distinguishes local abandonment from a notification sent to the
// peer and an independently observed acknowledgement. Forwarding proves no stop.
type Cancellation struct {
	Requested    bool                   `json:"requested"`
	Capability   CancellationCapability `json:"capability"`
	Forwarded    bool                   `json:"forwarded"`
	Acknowledged bool                   `json:"acknowledged"`
}

// Outcome is terminal only after Done closes. A nil Failure denotes successful
// response delivery, not merely successful backend computation.
type Outcome struct {
	Identity     Identity     `json:"identity"`
	Failure      *Failure     `json:"error,omitempty"`
	Cancellation Cancellation `json:"cancellation"`
}

// Request retains its admitted identity and deadline throughout the pipeline.
// It never owns the lifetime of the shared backend or keeper.
type Request struct {
	owner        *Coordinator
	identity     Identity
	ctx          context.Context
	cancel       context.CancelFunc
	stop         func() bool
	done         chan struct{}
	cancelSignal chan struct{}
	stage        Stage
	failure      *Error
	replyFailure *Error
	terminal     bool
	cancellation Cancellation
}

// Admit reserves bounded capacity immediately; it never waits in a hidden
// admission queue. Initialization/refresh may then consume the same deadline as
// backend work and delivery. Callers may supply an earlier deadline.
func (c *Coordinator) Admit(parent context.Context, identity Identity) (*Request, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := parent.Err(); err != nil {
		return nil, contextFailure(err, identity, StageQueued)
	}
	if identity != c.identity {
		return nil, NewError(CodeStaleGeneration, identity, nil)
	}
	if c.failure != nil {
		return nil, c.failure
	}
	if !c.active() {
		return nil, NewError(CodeNotReady, identity, nil)
	}
	// A cancelled request must not occupy the last slot merely because its
	// AfterFunc callback has not yet acquired the coordinator mutex.
	for request := range c.pending {
		request.expireLocked()
	}
	if len(c.pending) >= c.limits.MaxPending {
		return nil, NewError(CodeOverloaded, identity, nil)
	}
	ctx, cancel := context.WithTimeout(parent, c.limits.RequestTimeout)
	request := &Request{
		owner: c, identity: identity, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), cancelSignal: make(chan struct{}),
		stage: StageQueued, cancellation: Cancellation{Capability: CancellationUnknown},
	}
	switch c.state {
	case StateStarting, StateInitializing, StateLoading:
		request.stage = StageInitializing
	case StateDegraded:
		request.stage = StageRefreshing
	}
	c.pending[request] = struct{}{}
	request.stop = context.AfterFunc(ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		request.expireLocked()
	})
	return request, nil
}

// Context is the same bounded context for setup, refresh, work, and transport
// delivery. Adapters must use cancellation-aware writes and join their own work.
func (r *Request) Context() context.Context { return r.ctx }

// Done closes once, after the terminal outcome is fixed.
func (r *Request) Done() <-chan struct{} { return r.done }

// CancellationRequested closes only when dispatched, unfinished backend work
// needs cancellation. Unsupported transports still expose the local request;
// they must not claim that a notification was sent or the backend stopped.
func (r *Request) CancellationRequested() <-chan struct{} { return r.cancelSignal }

// Dispatch authorizes one backend operation only after semantic readiness.
// A not-ready response leaves the bounded request waiting for adapter evidence.
func (r *Request) Dispatch(capability CancellationCapability) error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.expireLocked() || r.terminal {
		return r.terminalError()
	}
	if capability != CancellationSupported && capability != CancellationUnsupported {
		return NewError(CodeInvalidConfiguration, r.identity, nil)
	}
	if r.stage == StageBackend || r.stage == StageDelivery {
		return NewError(CodeInvalidConfiguration, r.identity, nil)
	}
	if r.owner.state != StateReady {
		return NewError(CodeNotReady, r.identity, nil)
	}
	r.stage = StageBackend
	r.cancellation.Capability = capability
	return nil
}

// AcceptReply validates the captured generation before entering delivery.
// A stale reply is rejected without terminating a still-valid newer request.
// Backend success is not terminal: response delivery keeps the same deadline.
func (r *Request) AcceptReply(identity Identity, failure *Error) error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.expireLocked() || r.terminal {
		return r.terminalError()
	}
	if identity != r.identity || identity != r.owner.identity {
		return NewError(CodeStaleGeneration, identity, nil)
	}
	if r.stage != StageBackend {
		return NewError(CodeInvalidConfiguration, r.identity, nil)
	}
	if failure != nil {
		r.replyFailure = failure.at(StageBackend)
		r.replyFailure.failure.Identity = r.identity
	}
	r.stage = StageDelivery
	return nil
}

// Delivered records a complete response write. A writer must not call it after
// a partial write, and must itself honor Context; bytes already sent cannot be
// retracted by this policy model.
func (r *Request) Delivered() error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if r.expireLocked() || r.terminal {
		return r.terminalError()
	}
	if r.stage != StageDelivery {
		return NewError(CodeInvalidConfiguration, r.identity, nil)
	}
	r.finishLocked(r.replyFailure)
	return nil
}

// FailDelivery completes an unsuccessful transport write without exposing its
// arbitrary error text. A concurrent cancellation or deadline takes precedence
// if it was already observed by the caller context.
func (r *Request) FailDelivery(cause error) {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if !r.expireLocked() && !r.terminal {
		r.finishLocked(NewError(CodeBackendFailure, r.identity, cause).at(r.stage))
	}
}

func (r *Request) terminalError() error {
	if r.failure != nil {
		return r.failure
	}
	return NewError(CodeStaleGeneration, r.identity, nil)
}

func (r *Request) expireLocked() bool {
	if !r.terminal && r.ctx.Err() != nil {
		r.finishLocked(contextFailure(r.ctx.Err(), r.identity, r.stage))
		return true
	}
	return false
}

func contextFailure(cause error, identity Identity, stage Stage) *Error {
	code := CodeCancelled
	if errors.Is(cause, context.DeadlineExceeded) {
		code = CodeTimeout
	}
	return NewError(code, identity, cause).at(stage)
}

func (r *Request) finishLocked(failure *Error) {
	if r.terminal {
		return
	}
	if failure != nil && r.stage == StageBackend {
		code := failure.Data().Code
		if code == CodeCancelled || code == CodeTimeout || code == CodeStaleGeneration {
			r.cancellation.Requested = true
			close(r.cancelSignal)
		}
	}
	r.failure, r.terminal, r.stage = failure, true, StageDone
	delete(r.owner.pending, r)
	if r.stop != nil {
		r.stop()
	}
	r.cancel()
	close(r.done)
}

// MarkCancellationForwarded records an actual successful notification write.
// It is not an interruption acknowledgement and is invalid for unsupported peers.
func (r *Request) MarkCancellationForwarded() error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if !r.cancellation.Requested || r.cancellation.Capability != CancellationSupported {
		return NewError(CodeUnsupportedBackend, r.identity, nil)
	}
	r.cancellation.Forwarded = true
	return nil
}

// MarkCancellationAcknowledged requires explicit adapter evidence after forward.
// LSP/MCP fire-and-forget cancellation alone provides no such acknowledgement.
func (r *Request) MarkCancellationAcknowledged() error {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	if !r.cancellation.Forwarded {
		return NewError(CodeInvalidConfiguration, r.identity, nil)
	}
	r.cancellation.Acknowledged = true
	return nil
}

// Outcome returns a detached snapshot, available after Done closes. Cancellation
// forwarding/acknowledgement observations may be appended after local completion.
func (r *Request) Outcome() Outcome {
	r.owner.mu.Lock()
	defer r.owner.mu.Unlock()
	outcome := Outcome{Identity: r.identity, Cancellation: r.cancellation}
	if r.failure != nil {
		failure := r.failure.Data()
		outcome.Failure = &failure
	}
	return outcome
}
