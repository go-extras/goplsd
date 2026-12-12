package editor

import (
	"bufio"
	"context"
	"encoding/json"
	"net"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
)

// Upstream is the native side of one editor session: an LSP connection to
// the analysis engine, which the session forwards the editor's messages to.
type Upstream interface {
	Identity() contract.Identity
	// SessionID is the engine's session identifier, as gopls/handshake and
	// gopls/sessions report it.
	SessionID() string
	Done() <-chan struct{}
	// Initialized is called after the editor's initialize response and
	// initialized notification have been forwarded.
	Initialized(context.Context, json.RawMessage) error
	// OpenMCP leases a client on the session's native MCP tools.
	OpenMCP(context.Context) (manager.Client, error)
	Close() error
	// Connection carries frames to the engine. Reader reads frames from it,
	// after Initial, which holds frames received before forwarding began.
	Connection() net.Conn
	Reader() *bufio.Reader
	Initial() [][]byte
}

// Backend opens upstream sessions for editors.
type Backend interface {
	OpenEditor(context.Context, supervisor.SessionSpec) (Upstream, error)
}

// PoolBackend opens editor sessions in the supervised backend processes of
// pool.
func PoolBackend(pool *supervisor.Pool) Backend {
	if pool == nil {
		return nil
	}
	return poolBackend{pool: pool}
}

type poolBackend struct{ pool *supervisor.Pool }

func (b poolBackend) OpenEditor(ctx context.Context, spec supervisor.SessionSpec) (Upstream, error) {
	session, err := b.pool.OpenEditor(ctx, spec)
	if err != nil {
		return nil, err
	}
	return poolUpstream{session}, nil
}

type poolUpstream struct{ *supervisor.EditorSession }

func (u poolUpstream) SessionID() string     { return u.Handle().SessionID }
func (u poolUpstream) Connection() net.Conn  { return u.Conn }
func (u poolUpstream) Reader() *bufio.Reader { return u.EditorSession.Reader }
func (u poolUpstream) Initial() [][]byte     { return u.EditorSession.Initial }

func (u poolUpstream) OpenMCP(ctx context.Context) (manager.Client, error) {
	return u.EditorSession.OpenMCP(ctx)
}
