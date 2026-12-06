package supervisor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
)

// EditorSession is an independently owned, initially uninitialized LSP stream.
// It shares only the compatible process, never a keeper or another editor's
// buffers. Closing it invalidates every attached native MCP connection first.
type EditorSession struct {
	net.Conn
	Reader   *bufio.Reader
	Initial  [][]byte
	process  *process
	identity contract.Identity
	handle   backend.Handle
	done     chan struct{}
	mu       sync.Mutex
	isClosed bool
	once     sync.Once
	err      error
	ready    bool // guarded by process.mu
}

func traceStartupFailure(stage string, started time.Time, err error) {
	if err == nil {
		return
	}
	var operation string
	if backendErr, ok := errors.AsType[*backend.Error](err); ok {
		operation = backendErr.Operation()
	}
	cause := err
	if contractErr, ok := errors.AsType[*contract.Error](err); ok {
		cause = contractErr.Unwrap()
	}
	errno, _ := errors.AsType[syscall.Errno](err)
	exit := -1
	if processErr, ok := errors.AsType[*exec.ExitError](err); ok {
		exit = processErr.ExitCode()
	}
	fmt.Fprintf(os.Stderr, "editor-startup-diagnostic stage=%s elapsed_ms=%d type=%T cause_type=%T errno=%d exit=%d backend_operation=%q deadline=%t eof=%t\n",
		stage, time.Since(started).Milliseconds(), err, cause, errno, exit, operation,
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, io.EOF))
}

func (p *Pool) OpenEditor(ctx context.Context, spec SessionSpec) (_ *EditorSession, resultErr error) {
	started := time.Now()
	stage := "clone-spec"
	defer func() { traceStartupFailure(stage, started, resultErr) }()
	spec, err := cloneSpec(spec)
	if err != nil {
		return nil, err
	}
	stage = "reserve-process"
	proc, release, err := p.reserveProcess(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer release()
	spec.Identity.BackendEpoch = proc.epoch
	stage = "take-connection"
	conn, err := proc.takeConnection(ctx)
	if err != nil {
		return nil, err
	}
	s := &EditorSession{Conn: conn, Reader: bufio.NewReaderSize(conn, lspwire.MaxHeader), process: proc, identity: spec.Identity, done: make(chan struct{})}
	proc.mu.Lock()
	if proc.closing || len(proc.sessions)+len(proc.editors) >= 256 {
		proc.mu.Unlock()
		return nil, errors.Join(failure(contract.CodeResourceExhausted, spec.Identity, nil), conn.Close())
	}
	if proc.editors == nil {
		proc.editors = make(map[*EditorSession]struct{})
	}
	proc.editors[s] = struct{}{}
	proc.mu.Unlock()
	stage = "private-editor-handshake"
	startup, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	peer := &editorHandshake{session: s}
	handle, err := proc.adapter.BeginEditor(startup, spec.Identity, peer)
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.mu.Lock()
	s.handle = handle
	closed := s.isClosed
	s.mu.Unlock()
	if closed {
		proc.adapter.RetireSession(handle)
		return nil, failure(contract.CodeStaleGeneration, spec.Identity, nil)
	}
	select {
	case <-s.done:
		proc.adapter.RetireSession(handle)
		return nil, failure(contract.CodeStaleGeneration, spec.Identity, nil)
	default:
	}
	return s, nil
}

func (s *EditorSession) Identity() contract.Identity { return s.identity }
func (s *EditorSession) Handle() backend.Handle      { s.mu.Lock(); defer s.mu.Unlock(); return s.handle }
func (s *EditorSession) Done() <-chan struct{}       { return s.done }
func (s *EditorSession) Initialized(ctx context.Context, result json.RawMessage) error {
	if err := s.process.adapter.EditorInitialized(ctx, s.Handle(), result, true); err != nil {
		return err
	}
	s.process.mu.Lock()
	defer s.process.mu.Unlock()
	if s.process.closing {
		return failure(contract.CodeStaleGeneration, s.identity, nil)
	}
	s.ready = true
	return nil
}
func (s *EditorSession) OpenMCP(ctx context.Context) (*backend.MCPConnection, error) {
	return s.process.adapter.ConnectMCP(ctx, s.Handle(), nil)
}
func (s *EditorSession) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.isClosed = true
		handle := s.handle
		s.mu.Unlock()
		s.process.adapter.RetireSession(handle)
		s.err = s.Conn.Close()
		if errors.Is(s.err, net.ErrClosed) {
			s.err = nil
		}
		s.process.mu.Lock()
		delete(s.process.editors, s)
		s.process.markIdleLocked(time.Now())
		s.process.mu.Unlock()
		close(s.done)
	})
	return s.err
}

// The handshake completes before forwarding editor frames, so the temporary ID
// cannot collide with the downstream client's request namespace. Bounded native
// notifications observed before its reply are forwarded after this handoff.
type editorHandshake struct{ session *EditorSession }

func (p *editorHandshake) Call(ctx context.Context, method string, params, result any) (resultErr error) {
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "goplsd-handshake", "method": method, "params": params})
	if err != nil {
		return err
	}
	if err := lspwire.Write(ctx, p.session.Conn, raw); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(startupTimeout)
	}
	if err := p.session.SetReadDeadline(deadline); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, p.session.SetReadDeadline(time.Time{})) }()
	bytes := 0
	for {
		raw, err := lspwire.Read(p.session.Reader)
		if err != nil {
			return err
		}
		var response struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			return err
		}
		if string(response.ID) == `"goplsd-handshake"` {
			if len(response.Error) != 0 {
				return errors.New("native editor handshake failed")
			}
			return json.Unmarshal(response.Result, result)
		}
		bytes += len(raw)
		if len(response.ID) != 0 || response.Method == "" || len(p.session.Initial) >= 64 || bytes > lspwire.MaxFrame {
			return errors.New("unexpected native pre-initialization frame")
		}
		p.session.Initial = append(p.session.Initial, raw)
	}
}

func (*editorHandshake) Notify(context.Context, string, any) error {
	return errors.New("notification is not supported during editor handshake")
}

// TryDrainIdleShard atomically refuses automatic recycling while an editor owns
// the process. Setting closing under the same lock prevents an in-flight editor
// connection from being published between the pin check and the drain worker.
func (p *Pool) TryDrainIdleShard(ctx context.Context, shard string) (bool, error) {
	p.mu.Lock()
	e := p.entries[shard]
	if e == nil {
		p.mu.Unlock()
		return true, nil
	}
	select {
	case <-e.ready:
	default:
		p.mu.Unlock()
		return false, nil
	}
	if e.process != nil {
		e.process.mu.Lock()
		if len(e.process.editors) > 0 || len(e.process.sessions) > 0 || e.process.pending > 0 {
			e.process.mu.Unlock()
			p.mu.Unlock()
			return false, nil
		}
		if !e.draining {
			e.process.closing = true
		}
		e.process.mu.Unlock()
	}
	if !e.draining && !p.closed {
		e.draining = true
		e.drained = make(chan struct{})
		p.wg.Add(1)
		// #nosec G118 -- The pool owns this bounded drain and joins it before releasing the process slot.
		go p.drain(shard, e)
	}
	done := e.drained
	p.mu.Unlock()
	if done == nil {
		return false, failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-done:
		return true, e.drainErr
	}
}
