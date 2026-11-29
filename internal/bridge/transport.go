// Package bridge carries native MCP over a bounded, per-client stdio stream.
package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	MaxFrame         = 1 << 20
	maxOutput        = 4 << 20
	maxCalls         = 8
	maxNotifications = 64
	maxBytes         = 8 << 20
	ticketHeader     = "X-Goplsd-Notification"
	receivedHeader   = "X-Goplsd-Received"
	callHeader       = "X-Goplsd-Call"
)

type frame struct {
	bytes     int
	cancelled bool
	ticket    string
	delivery  *delivery
}

type delivery struct {
	ctx     context.Context
	release func()
	cancel  context.CancelFunc
	once    sync.Once
}

func (d *delivery) close() { d.once.Do(func() { d.cancel(); d.release() }) }

// Transport enforces bounds before the SDK's asynchronous request queue. Each
// instance belongs to one downstream connection; request IDs never cross it.
type Transport struct {
	conn          net.Conn
	reader        *bufio.Reader
	mu            sync.Mutex
	writeMu       sync.Mutex
	pending       map[jsonrpc.ID]frame
	notifications map[string]int
	bytes         int
	ticket        uint64
	closed        bool
}

func NewTransport(conn net.Conn, reader *bufio.Reader) *Transport {
	if reader == nil {
		reader = bufio.NewReaderSize(conn, MaxFrame+1)
	}
	return &Transport{conn: conn, reader: reader, pending: make(map[jsonrpc.ID]frame), notifications: make(map[string]int)}
}

func (t *Transport) Connect(context.Context) (mcp.Connection, error) { return t, nil }
func (*Transport) SupportsProtocolVersion(version string) bool       { return version == "2025-11-25" }
func (*Transport) SessionID() string                                 { return "" }

func (t *Transport) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := t.reader.ReadSlice('\n')
		if err != nil {
			return nil, err
		}
		if len(line) > MaxFrame {
			return nil, contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
		msg, err := jsonrpc.DecodeMessage(line)
		if err != nil {
			return nil, err
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok {
			return msg, nil
		}
		extra := &mcp.RequestExtra{Header: http.Header{receivedHeader: []string{strconv.FormatInt(time.Now().UnixNano(), 10)}}}
		req.Extra = extra
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return nil, io.ErrClosedPipe
		}
		if req.ID.IsValid() {
			if _, exists := t.pending[req.ID]; exists {
				t.mu.Unlock()
				return nil, errors.New("duplicate active MCP request ID")
			}
			if len(t.pending) >= maxCalls || t.bytes+len(line) > maxBytes {
				t.mu.Unlock()
				failure := contract.NewError(contract.CodeOverloaded, contract.Identity{}, nil)
				if err := t.writeMessage(ctx, &jsonrpc.Response{ID: req.ID, Error: rpcError(failure)}); err != nil {
					return nil, err
				}
				continue
			}
			t.ticket++
			ticket := strconv.FormatUint(t.ticket, 10)
			extra.Header.Set(callHeader, ticket)
			t.pending[req.ID] = frame{bytes: len(line), ticket: ticket}
			t.bytes += len(line)
		} else {
			if len(t.notifications) >= maxNotifications || t.bytes+len(line) > maxBytes {
				t.mu.Unlock()
				return nil, contract.NewError(contract.CodeOverloaded, contract.Identity{}, nil)
			}
			if req.Method == "notifications/cancelled" {
				var params mcp.CancelledParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					t.mu.Unlock()
					return nil, err
				}
				id, err := jsonrpc.MakeID(params.RequestID)
				if err != nil {
					t.mu.Unlock()
					return nil, err
				}
				if pending, exists := t.pending[id]; exists {
					pending.cancelled = true
					if pending.delivery != nil {
						pending.delivery.cancel()
					}
					t.pending[id] = pending
				}
			}
			t.ticket++
			ticket := strconv.FormatUint(t.ticket, 10)
			t.notifications[ticket] = len(line)
			t.bytes += len(line)
			extra.Header.Set(ticketHeader, ticket)
		}
		t.mu.Unlock()
		return msg, nil
	}
}

func (t *Transport) finishNotification(request mcp.Request) {
	if extra := request.GetExtra(); extra != nil {
		ticket := extra.Header.Get(ticketHeader)
		t.mu.Lock()
		t.bytes -= t.notifications[ticket]
		delete(t.notifications, ticket)
		t.mu.Unlock()
	}
}

func (t *Transport) Write(ctx context.Context, msg jsonrpc.Message) error {
	if response, ok := msg.(*jsonrpc.Response); ok {
		t.mu.Lock()
		pending := t.pending[response.ID]
		// Cancellation consumes the response without putting it on the wire.
		// Keep the admission slot until the handler has actually finished.
		cancelled := pending.cancelled
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			delivery := t.pending[response.ID].delivery
			t.bytes -= t.pending[response.ID].bytes
			delete(t.pending, response.ID)
			t.mu.Unlock()
			if delivery != nil {
				delivery.close()
			}
		}()
		if cancelled {
			return nil
		}
		if pending.delivery != nil {
			ctx = pending.delivery.ctx
			if err := ctx.Err(); err != nil {
				t.mu.Lock()
				cancelled = t.pending[response.ID].cancelled
				t.mu.Unlock()
				if cancelled {
					return nil
				}
				code := contract.CodeStaleGeneration
				if errors.Is(err, context.DeadlineExceeded) {
					code = contract.CodeTimeout
				}
				return t.writeMessage(context.WithoutCancel(ctx), &jsonrpc.Response{ID: response.ID, Error: rpcError(contract.NewError(code, contract.Identity{}, err))})
			}
		}
	}
	return t.writeMessage(ctx, msg)
}

func (t *Transport) writeMessage(ctx context.Context, msg jsonrpc.Message) error {
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	if len(data) > maxOutput {
		response, ok := msg.(*jsonrpc.Response)
		if !ok {
			return contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
		data, err = jsonrpc.EncodeMessage(&jsonrpc.Response{ID: response.ID, Error: rpcError(contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil))})
		if err != nil {
			return err
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(interrupted)
		if err := t.conn.SetWriteDeadline(time.Now()); err != nil {
			t.mu.Lock()
			t.closed = true
			t.mu.Unlock()
		}
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	data = append(data, '\n')
	for len(data) > 0 {
		n, err := t.conn.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func (t *Transport) Close() error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	err := t.conn.Close()
	// A closed socket cannot accept a late result. Join the active write before
	// releasing delivery pins so replacement never races accepted output.
	t.writeMu.Lock()
	t.mu.Lock()
	var deliveries []*delivery
	for id, pending := range t.pending {
		if pending.delivery != nil {
			deliveries = append(deliveries, pending.delivery)
		}
		delete(t.pending, id)
	}
	t.mu.Unlock()
	t.writeMu.Unlock()
	for _, delivery := range deliveries {
		delivery.close()
	}
	return err
}

func (t *Transport) pin(request mcp.Request, ctx context.Context, release func()) error {
	extra := request.GetExtra()
	if extra == nil {
		return contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil)
	}
	ticket := extra.Header.Get(callHeader)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return contract.NewError(contract.CodeCancelled, contract.Identity{}, nil)
	}
	for id, pending := range t.pending {
		if pending.ticket == ticket && ticket != "" {
			if pending.delivery != nil {
				return contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil)
			}
			owned, cancel := context.WithCancel(ctx)
			if pending.cancelled {
				cancel()
			}
			pending.delivery = &delivery{ctx: owned, release: release, cancel: cancel}
			t.pending[id] = pending
			return nil
		}
	}
	return contract.NewError(contract.CodeStaleGeneration, contract.Identity{}, nil)
}
