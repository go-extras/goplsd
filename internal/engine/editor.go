package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
)

// handshakeID identifies the broker's own request on an editor connection
// before the editor's messages are forwarded.
const handshakeID = `"goplsd-engine-handshake"`

// OpenEditor opens an engine session for one editor. It implements
// [editor.Backend]: the editor session forwards the editor's messages to the
// returned connection.
func (f *Factory) OpenEditor(ctx context.Context, spec supervisor.SessionSpec) (editor.Upstream, error) {
	engine, epoch := f.current()
	identity := spec.Identity
	identity.BackendEpoch = epoch
	if err := f.checkGo(identity, spec.GoExecutable); err != nil {
		return nil, err
	}
	serveCtx, stop := context.WithCancel(context.Background())
	server, conn := net.Pipe()
	u := &editorUpstream{engine: engine, identity: identity, conn: conn, reader: bufio.NewReaderSize(conn, lspwire.MaxHeader),
		stop: stop, done: make(chan struct{})}
	go func() {
		u.servedErr = engine.ServeLSP(serveCtx, server)
		close(u.done)
	}()
	if err := u.handshake(ctx); err != nil {
		return nil, errors.Join(contract.NewError(contract.CodeBackendFailure, identity, err), u.Close())
	}
	return u, nil
}

func (f *Factory) checkGo(identity contract.Identity, goExecutable string) error {
	selected, err := resolveExecutable(goExecutable)
	if err != nil || selected != f.goExecutable {
		return contract.NewError(contract.CodeInvalidConfiguration, identity,
			fmt.Errorf("the embedded engine runs %s, but the profile selects %s", f.goExecutable, goExecutable))
	}
	return nil
}

// editorUpstream is an engine session that an editor drives directly.
type editorUpstream struct {
	engine    *Engine
	identity  contract.Identity
	sessionID string
	conn      net.Conn
	reader    *bufio.Reader
	initial   [][]byte
	stop      context.CancelFunc
	done      chan struct{}
	servedErr error

	closeOnce sync.Once
	closeErr  error
}

// handshake asks the engine for the session ID before the editor's first
// message. Frames that arrive before the answer are kept for the editor.
func (u *editorUpstream) handshake(ctx context.Context) error {
	request, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(handshakeID), "method": "gopls/handshake", "params": map[string]any{}})
	if err != nil {
		return err
	}
	if err := lspwire.Write(ctx, u.conn, request); err != nil {
		return err
	}
	for {
		raw, err := lspwire.Read(u.reader)
		if err != nil {
			return err
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result struct {
				SessionID string `json:"sessionID"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &message); err != nil {
			return err
		}
		if message.Method != "" || string(message.ID) != handshakeID {
			u.initial = append(u.initial, raw)
			continue
		}
		if len(message.Error) > 0 || message.Result.SessionID == "" {
			return fmt.Errorf("gopls/handshake failed: %s", message.Error)
		}
		u.sessionID = message.Result.SessionID
		return nil
	}
}

func (u *editorUpstream) Identity() contract.Identity { return u.identity }
func (u *editorUpstream) SessionID() string           { return u.sessionID }
func (u *editorUpstream) Done() <-chan struct{}       { return u.done }
func (u *editorUpstream) Connection() net.Conn        { return u.conn }
func (u *editorUpstream) Reader() *bufio.Reader       { return u.reader }
func (u *editorUpstream) Initial() [][]byte           { return u.initial }

// Initialized has nothing to verify: the engine runs in this process.
func (u *editorUpstream) Initialized(context.Context, json.RawMessage) error {
	select {
	case <-u.done:
		return contract.NewError(contract.CodeStaleGeneration, u.identity, u.servedErr)
	default:
		return nil
	}
}

func (u *editorUpstream) OpenMCP(ctx context.Context) (manager.Client, error) {
	return connectMCP(ctx, u.engine, u.sessionID, u.identity)
}

func (u *editorUpstream) Close() error {
	u.closeOnce.Do(func() {
		u.closeErr = u.conn.Close()
		if errors.Is(u.closeErr, net.ErrClosed) {
			u.closeErr = nil
		}
		u.stop()
	})
	return u.closeErr
}
