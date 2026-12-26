package engine

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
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
	if err := checkGo(identity, spec.GoExecutable, spec.Environment); err != nil {
		return nil, err
	}
	var lists *sessionLists
	if f.options.Sharing && spec.Inventory.Revision != "" {
		lists = engine.lists.forSession(spec.InventoryScope, spec.Inventory, false)
	}
	serveCtx, stop := context.WithCancel(lists.context(context.Background()))
	server, conn := net.Pipe()
	u := &editorUpstream{engine: engine, identity: identity, conn: conn, reader: bufio.NewReaderSize(conn, lspwire.MaxHeader), lists: lists,
		stop: stop, done: make(chan struct{}), cacheRoot: filepath.Join(f.runtimeDir, "editor-cgo", rand.Text()),
		spec:           manager.Spec{Root: spec.Root, Environment: spec.Environment, GoExecutable: spec.GoExecutable},
		cgoToolAdapter: f.options.CgoToolAdapter}
	if err := u.RenewBuildInputs(ctx); err != nil {
		stop()
		return nil, contract.NewError(contract.CodeWorkspaceLoadFailed, identity, errors.Join(err, conn.Close(), server.Close(), os.RemoveAll(u.cacheRoot)))
	}
	go func() {
		serveErr := engine.ServeLSP(serveCtx, server)
		lists.drop()
		u.inputsMu.Lock()
		u.inputsClosed = true
		u.servedErr = errors.Join(serveErr, os.RemoveAll(u.cacheRoot))
		u.inputsMu.Unlock()
		close(u.done)
	}()
	if err := u.handshake(ctx); err != nil {
		return nil, errors.Join(contract.NewError(contract.CodeBackendFailure, identity, err), u.Close())
	}
	f.editors.Add(1)
	return u, nil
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
	lists     *sessionLists // nil without sharing

	spec           manager.Spec
	cacheRoot      string
	cgoToolAdapter string
	inputsMu       sync.Mutex
	inputs         *cgoInputs
	previous       *cgoInputs
	environment    []string
	inputsClosed   bool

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

// EndLoads reports whether the session has loaded its packages.
func (u *editorUpstream) EndLoads() bool { return u.lists == nil || u.lists.EndLoads() }

// SettleLoad ends the use of package lists of other sessions. It implements
// [manager.LoadSettler].
func (u *editorUpstream) SettleLoad(ctx context.Context, before, after watch.Snapshot) {
	u.lists.settle(ctx, before, after)
}

// Initialized has nothing to verify: the engine runs in this process.
func (u *editorUpstream) Initialized(context.Context, json.RawMessage) error {
	select {
	case <-u.done:
		return contract.NewError(contract.CodeStaleGeneration, u.identity, u.servedErr)
	default:
		return nil
	}
}

// BuildEnvironment returns the environment configured by the broker for
// the core. The editor's own settings remain bound to the named profile.
func (u *editorUpstream) BuildEnvironment() []string {
	u.inputsMu.Lock()
	defer u.inputsMu.Unlock()
	if u.inputs == nil {
		return nil
	}
	return u.environment
}

func (u *editorUpstream) BuildInputsCurrent(ctx context.Context, before, after watch.Snapshot) (bool, error) {
	u.inputsMu.Lock()
	defer u.inputsMu.Unlock()
	if u.inputsClosed {
		return false, net.ErrClosed
	}
	if u.inputs != nil && before.Revision != after.Revision && u.inputs.changed(before, after) {
		return false, nil
	}
	return u.inputs.current(ctx)
}

// RenewBuildInputs allocates an independent cache generation. A Go command
// already running for the prior view cannot write into the new cache.
func (u *editorUpstream) RenewBuildInputs(ctx context.Context) error {
	u.inputsMu.Lock()
	defer u.inputsMu.Unlock()
	if u.inputsClosed {
		return net.ErrClosed
	}
	inputs, err := observeCgo(ctx, u.spec, u.cacheRoot)
	if err != nil {
		return err
	}
	environment, err := inputs.environment(u.spec.Environment, u.cgoToolAdapter)
	if err != nil {
		return errors.Join(err, inputs.release())
	}
	u.previous = u.inputs
	u.inputs, u.environment = inputs, environment
	return nil
}

// BuildInputsApplied drops the older cache once the core has retired the
// views that used it.
func (u *editorUpstream) BuildInputsApplied() error {
	u.inputsMu.Lock()
	defer u.inputsMu.Unlock()
	if err := u.previous.release(); err != nil {
		return err
	}
	u.previous = nil
	return nil
}

func (u *editorUpstream) OpenMCP(ctx context.Context) (manager.Client, error) {
	return connectMCP(ctx, u.engine, u.sessionID, u.identity)
}

func (u *editorUpstream) Close() error {
	u.closeOnce.Do(func() {
		u.lists.drop()
		u.closeErr = u.conn.Close()
		if errors.Is(u.closeErr, net.ErrClosed) {
			u.closeErr = nil
		}
		u.stop()
	})
	return u.closeErr
}
