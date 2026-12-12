package engine

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// mcpCloseTimeout bounds how long Close waits for active requests before it
// cancels them.
var mcpCloseTimeout = 5 * time.Second

// mcpClient is a client of an engine session's native MCP server over an
// in-memory transport. Closing it ends its requests within a bounded time.
type mcpClient struct {
	client   *mcp.ClientSession
	server   *mcp.ServerSession
	identity contract.Identity
	// closeTransport interrupts both ends without waiting for SDK handlers.
	closeTransport func() error
	// ctx ends when Close stops waiting for active requests.
	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
}

func newMCPClient(ctx context.Context, server *mcp.Server, identity contract.Identity) (*mcpClient, error) {
	serverConn, clientConn := net.Pipe()
	closeTransport := func() error { return errors.Join(serverConn.Close(), clientConn.Close()) }
	serverSession, err := server.Connect(ctx, &mcp.IOTransport{Reader: serverConn, Writer: serverConn}, nil)
	if err != nil {
		return nil, contract.NewError(contract.CodeBackendFailure, identity, errors.Join(err, closeTransport()))
	}
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "goplsd", Version: "engine"}, nil).Connect(ctx, &mcp.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	if err != nil {
		return nil, contract.NewError(contract.CodeBackendFailure, identity, errors.Join(err, closeTransport(), serverSession.Close()))
	}
	owned, cancel := context.WithCancel(context.Background())
	return &mcpClient{client: clientSession, server: serverSession, identity: identity, ctx: owned, cancel: cancel,
		closeTransport: closeTransport, closeDone: make(chan struct{})}, nil
}

// bound returns a context that also ends when Close gives up on active
// requests.
func (c *mcpClient) bound(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

func (c *mcpClient) InitializeResult() *mcp.InitializeResult { return c.client.InitializeResult() }

func (c *mcpClient) ListTools(ctx context.Context, params *mcp.ListToolsParams) (*mcp.ListToolsResult, error) {
	ctx, done := c.bound(ctx)
	defer done()
	return c.client.ListTools(ctx, params)
}

func (c *mcpClient) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	ctx, done := c.bound(ctx)
	defer done()
	return c.client.CallTool(ctx, params)
}

// Close lets active requests finish for up to mcpCloseTimeout, then cancels
// them and interrupts the transport. Both SDK sessions get a bounded cleanup
// period, even when a server handler ignores cancellation. It is idempotent.
func (c *mcpClient) Close() error {
	c.closeOnce.Do(func() { go c.close() })
	<-c.closeDone
	return c.closeErr
}

func (c *mcpClient) close() {
	defer close(c.closeDone)
	defer c.cancel()
	// Neither SDK Close may run on this goroutine: both wait for handlers.
	// Close the client first so active server handlers can still send responses
	// during the graceful period. The buffered result lets cleanup finish after
	// a timeout once an uncooperative handler exits.
	joined := make(chan error, 1)
	go func() { joined <- errors.Join(c.client.Close(), c.server.Close()) }()
	timer := time.NewTimer(mcpCloseTimeout)
	defer timer.Stop()
	select {
	case err := <-joined:
		c.closeErr = err
		return
	case <-timer.C:
	}
	c.cancel()
	transportErr := c.closeTransport()
	failure := contract.NewError(contract.CodeTimeout, c.identity, errors.New("active MCP requests did not finish before close"))
	timer.Reset(2 * time.Second)
	select {
	case err := <-joined:
		c.closeErr = errors.Join(failure, transportErr, err)
	case <-timer.C:
		c.closeErr = errors.Join(failure, transportErr)
	}
}
