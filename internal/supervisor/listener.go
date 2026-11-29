package supervisor

import (
	"context"
	"net"
	"os"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

// waitPrivateListener waits only for the bind-before-listen phase of an owned
// child. No LSP request has been sent, and every attempt repeats localipc's
// path/peer authentication. All other errors, process exit, and cancellation
// fail immediately. The startup owner supplies the bounded deadline.
func waitPrivateListener(ctx context.Context, done <-chan struct{}, path string, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-done:
			return nil, os.ErrProcessDone
		default:
		}
		conn, err := dial(ctx, path)
		if err == nil {
			return conn, nil
		}
		if !listenerPending(err) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return nil, os.ErrProcessDone
		case <-ticker.C:
		}
	}
}

func (p *process) takeConnection(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return nil, failure(contract.CodeBackendFailure, contract.Identity{BackendEpoch: p.epoch}, nil)
	}
	conn := p.initial
	p.initial = nil
	p.mu.Unlock()
	if conn != nil {
		return conn, nil
	}
	// A published backend has already accepted an authenticated connection.
	// Fail a later refusal directly; reconnecting cannot repair an in-flight
	// native operation and must not silently bind it to another epoch.
	return localipc.Dial(ctx, p.socket)
}
