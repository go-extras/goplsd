// Package bridge carries native MCP over a bounded, per-client stdio stream.
package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	segmentjson "github.com/segmentio/encoding/json"

	"github.com/go-extras/goplsd/internal/contract"
)

const (
	MaxFrame                = 1 << 20
	maxOutput               = 4 << 20
	maxCalls                = 8
	maxNotifications        = 64
	maxBytes                = 8 << 20
	indexedCallCohortWindow = 5 * time.Millisecond
	hybridCallCohortWindow  = time.Millisecond
	ticketHeader            = "X-Goplsd-Notification"
	receivedHeader          = "X-Goplsd-Received"
	callHeader              = "X-Goplsd-Call"
	sequenceHeader          = "X-Goplsd-Minimum-Sequence"
)

type frame struct {
	bytes     int
	cancelled bool
	ticket    string
	cohort    *callCohort
	delivery  *delivery
}

type callCohort struct {
	ready        chan struct{}
	members      int
	checkMu      sync.Mutex
	checkStarted bool
	checkDone    chan struct{}
	checkErr     error
}

type delivery struct {
	ctx     context.Context
	release func(sent bool)
	cancel  context.CancelFunc
	once    sync.Once
	sent    atomic.Bool // the peer got the result and not a later error
}

func (d *delivery) close() { d.once.Do(func() { d.cancel(); d.release(d.sent.Load()) }) }

// Transport enforces bounds before the SDK's asynchronous request queue. Each
// instance belongs to one downstream connection; request IDs never cross it.
type Transport struct {
	conn          net.Conn
	reader        *bufio.Reader
	mu            sync.Mutex
	writeMu       sync.Locker
	pending       map[jsonrpc.ID]frame
	deliverySlots chan struct{}
	notifications map[string]int
	bytes         int
	ticket        uint64
	cohortWindow  time.Duration
	cohortEpoch   uint64
	cohortReady   *callCohort
	cohortTimer   *time.Timer
	serialCalls   bool
	closed        bool
}

func NewTransport(conn net.Conn, reader *bufio.Reader) *Transport {
	if reader == nil {
		reader = bufio.NewReaderSize(conn, MaxFrame+1)
	}
	return &Transport{
		conn:          conn,
		reader:        reader,
		writeMu:       &sync.Mutex{},
		pending:       make(map[jsonrpc.ID]frame),
		deliverySlots: make(chan struct{}, maxCalls),
		notifications: make(map[string]int),
	}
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
			// The SDK ends the session on any read error. JSON-RPC 2.0 instead
			// answers a frame it cannot decode with a null-ID error.
			if reply := decodeFailure(line); reply != nil {
				if err := t.writeFrame(ctx, nil, reply); err != nil {
					return nil, err
				}
			}
			continue
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok {
			return msg, nil
		}
		// The SDK rejects unknown/malformed notifications before middleware.
		// Drop those before charging admission; they have no response on which
		// a charge could otherwise be released.
		if !req.ID.IsValid() && !validNotification(req) {
			continue
		}
		extra := &mcp.RequestExtra{Header: http.Header{receivedHeader: []string{strconv.FormatInt(time.Now().UnixNano(), 10)}}}
		if sequence := wireMinimumSequence(req); sequence != "" {
			extra.Header.Set(sequenceHeader, sequence)
		}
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
			pending := frame{bytes: len(line), ticket: ticket}
			if req.Method == "tools/call" {
				pending.cohort = t.joinCallCohortLocked()
			}
			t.pending[req.ID] = pending
			t.bytes += len(line)
		} else {
			if len(t.notifications) >= maxNotifications || t.bytes+len(line) > maxBytes {
				t.mu.Unlock()
				return nil, contract.NewError(contract.CodeOverloaded, contract.Identity{}, nil)
			}
			if req.Method == "notifications/cancelled" {
				var params mcp.CancelledParams
				// Already validated using the SDK's case-sensitive decoder.
				decode := segmentjson.NewDecoder(bytes.NewReader(req.Params))
				decode.DontMatchCaseInsensitiveStructFields()
				decodeErr := decode.Decode(&params)
				id, err := jsonrpc.MakeID(params.RequestID)
				if pending, exists := t.pending[id]; exists && decodeErr == nil && err == nil {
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

func (t *Transport) enableCallCohorts(window time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pending) != 0 || window <= 0 || t.cohortWindow > 0 {
		return
	}
	t.cohortWindow = window
}

// joinCallCohortLocked groups a burst at the transport boundary, before the
// global manager admission limit can split one agent's simultaneous calls into
// separate checkout observations. The quiet window affects scheduling only;
// every call retains its own admission, cancellation, and result validation.
func (t *Transport) joinCallCohortLocked() *callCohort {
	if t.cohortWindow <= 0 {
		return nil
	}
	// Once a call completed its enrollment alone, a connection with no
	// outstanding or buffered calls can dispatch its next call directly.
	// An observed burst resumes enrollment before sharing any binding check.
	if len(t.pending) > 0 || t.reader.Buffered() > 0 {
		t.serialCalls = false
	} else if t.serialCalls {
		return nil
	}
	if t.cohortReady == nil {
		t.cohortReady = &callCohort{ready: make(chan struct{}), checkDone: make(chan struct{})}
	}
	ready := t.cohortReady
	ready.members++
	t.cohortEpoch++
	epoch := t.cohortEpoch
	if t.cohortTimer != nil {
		t.cohortTimer.Stop()
	}
	if ready.members == maxCalls {
		close(ready.ready)
		t.cohortReady = nil
		t.cohortTimer = nil
		return ready
	}
	t.cohortTimer = time.AfterFunc(t.cohortWindow, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.closed || t.cohortEpoch != epoch || t.cohortReady != ready {
			return
		}
		t.serialCalls = ready.members == 1 && len(t.pending) == 1
		close(ready.ready)
		t.cohortReady = nil
		t.cohortTimer = nil
	})
	return ready
}

type callCohortKey struct{}

func (t *Transport) waitCallCohort(ctx context.Context, request mcp.Request) (context.Context, error) {
	extra := request.GetExtra()
	if extra == nil {
		return ctx, contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil)
	}
	ticket := extra.Header.Get(callHeader)
	t.mu.Lock()
	var cohort *callCohort
	for _, pending := range t.pending {
		if pending.ticket == ticket && ticket != "" {
			cohort = pending.cohort
			break
		}
	}
	t.mu.Unlock()
	if cohort == nil {
		return ctx, nil
	}
	select {
	case <-cohort.ready:
		return context.WithValue(ctx, callCohortKey{}, cohort), nil
	case <-ctx.Done():
		return ctx, ctx.Err()
	}
}

// ShareCallCohortCheck runs one binding check for calls that arrived in the
// same indexed transport burst. It does not retain evidence for a later burst.
func ShareCallCohortCheck(ctx context.Context, check func(context.Context) error) error {
	cohort, ok := ctx.Value(callCohortKey{}).(*callCohort)
	if !ok {
		return check(ctx)
	}
	cohort.checkMu.Lock()
	leader := !cohort.checkStarted
	if leader {
		cohort.checkStarted = true
	}
	done := cohort.checkDone
	cohort.checkMu.Unlock()
	if leader {
		err := check(ctx)
		cohort.checkMu.Lock()
		cohort.checkErr = err
		close(done)
		cohort.checkMu.Unlock()
		return err
	}
	select {
	case <-done:
		cohort.checkMu.Lock()
		err := cohort.checkErr
		cohort.checkMu.Unlock()
		// A leader's context belongs only to that request. Its cancellation
		// cannot establish the binding for live followers in the same cohort.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return check(ctx)
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Capture the bridge's numeric extension before the SDK decodes Meta into
// float64. Only transport-owned metadata carries this validation result; other
// native fields and the original request bytes remain unchanged.
func wireMinimumSequence(request *jsonrpc.Request) string {
	if request.Method != "tools/list" && request.Method != "tools/call" {
		return ""
	}
	var params struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	// Match the SDK's case-sensitive struct/map decoding, including merging
	// duplicate _meta objects and clearing the map on a later null value.
	decoder := segmentjson.NewDecoder(bytes.NewReader(request.Params))
	decoder.DontMatchCaseInsensitiveStructFields()
	if decoder.Decode(&params) != nil {
		return "" // The SDK owns malformed native parameter errors.
	}
	value, present := params.Meta[MinimumSequenceKey]
	if !present {
		return ""
	}
	sequence, err := minimumSequence(mcp.Meta{MinimumSequenceKey: value})
	if err != nil {
		return "invalid"
	}
	return strconv.FormatUint(sequence, 10)
}

// Keep this list aligned with the four server notifications in the pinned SDK.
// DecodeMessage has already enforced its JSON nesting bound. Matching the same
// case-sensitive decoder ensures every charged notification reaches middleware.
func validNotification(request *jsonrpc.Request) bool {
	var params any
	switch request.Method {
	case "notifications/cancelled":
		// The SDK cancellation preempter runs before receiving middleware and
		// rejects missing params or invalid ID types there. Match that path as
		// well as the ordinary typed-parameter decoder before charging a slot.
		var cancelled mcp.CancelledParams
		decoder := segmentjson.NewDecoder(bytes.NewReader(request.Params))
		decoder.DontMatchCaseInsensitiveStructFields()
		if err := decoder.Decode(&cancelled); err != nil {
			return false
		}
		_, err := jsonrpc.MakeID(cancelled.RequestID)
		return err == nil
	case "notifications/initialized":
		params = &mcp.InitializedParams{}
	case "notifications/roots/list_changed":
		params = &mcp.RootsListChangedParams{} //nolint:staticcheck // Roots notifications are part of the qualified MCP 2025-11-25 protocol.
	case "notifications/progress":
		if len(request.Params) == 0 || bytes.Equal(bytes.TrimSpace(request.Params), []byte("null")) {
			return false
		}
		params = &mcp.ProgressNotificationParams{}
	default:
		return false
	}
	if len(request.Params) == 0 {
		return true
	}
	decoder := segmentjson.NewDecoder(bytes.NewReader(request.Params))
	decoder.DontMatchCaseInsensitiveStructFields()
	return decoder.Decode(params) == nil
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
	response, ok := msg.(*jsonrpc.Response)
	if !ok {
		return t.writeMessage(ctx, msg)
	}
	t.mu.Lock()
	pending := t.pending[response.ID]
	t.mu.Unlock()
	if pending.delivery != nil {
		ctx = pending.delivery.ctx
	}
	err := t.writeMessage(ctx, msg)
	// writeFrame frees the ID before the peer can read the response. Free it
	// here on the paths that wrote nothing, then end the delivery.
	t.release(response.ID, pending.ticket)
	if pending.delivery != nil {
		pending.delivery.close()
	}
	return err
}

// release frees an answered request ID and its admission bytes. JSON-RPC
// lets a client reuse an ID once the response arrives; the ticket keeps a
// request that already reused it from losing its own entry.
func (t *Transport) release(id jsonrpc.ID, ticket string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pending, ok := t.pending[id]; ok && pending.ticket == ticket {
		t.bytes -= pending.bytes
		delete(t.pending, id)
	}
}

var (
	parseErrorFrame     = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`)
	invalidRequestFrame = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"invalid request"}}`)
)

// decodeFailure returns the error frame for a line the SDK cannot decode. It
// returns nil for a response-shaped object, such as a null-ID error from a
// peer: answering it would let two transports exchange errors forever.
func decodeFailure(line []byte) []byte {
	if !json.Valid(line) {
		return slices.Clone(parseErrorFrame)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(line, &object) == nil {
		_, method := object["method"]
		_, result := object["result"]
		_, failure := object["error"]
		if !method && (result || failure) {
			return nil
		}
	}
	return slices.Clone(invalidRequestFrame)
}

func (t *Transport) writeMessage(ctx context.Context, msg jsonrpc.Message) error {
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return err
	}
	if len(data)+1 > maxOutput {
		response, ok := msg.(*jsonrpc.Response)
		if !ok {
			return contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
		data, err = jsonrpc.EncodeMessage(&jsonrpc.Response{ID: response.ID, Error: rpcError(contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil))})
		if err != nil {
			return err
		}
	}
	return t.writeFrame(ctx, msg, data)
}

// writeFrame writes one encoded frame. msg is nil for a frame that answers
// no admitted request.
func (t *Transport) writeFrame(ctx context.Context, msg jsonrpc.Message, data []byte) (resultErr error) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	closed := t.closed
	var pending frame
	response, isResponse := msg.(*jsonrpc.Response)
	if isResponse {
		pending = t.pending[response.ID]
	}
	t.mu.Unlock()
	// A response can wait behind a different request on this client's stream.
	// Cancellation while waiting consumes it without closing the connection.
	if pending.cancelled {
		return nil
	}
	if closed {
		return net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		if pending.delivery == nil {
			return err
		}
		code := contract.CodeStaleGeneration
		if errors.Is(err, context.DeadlineExceeded) {
			code = contract.CodeTimeout
		}
		data, err = jsonrpc.EncodeMessage(&jsonrpc.Response{ID: response.ID, Error: rpcError(contract.NewError(code, contract.Identity{}, err))})
		if err != nil {
			return err
		}
		pending.delivery = nil
		ctx = context.WithoutCancel(ctx)
	}
	written := 0
	defer func() {
		if resultErr != nil && written == 0 && isResponse {
			t.mu.Lock()
			current, ok := t.pending[response.ID]
			t.mu.Unlock()
			if ok && current.ticket == pending.ticket && current.cancelled {
				resultErr = nil
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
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
	if isResponse {
		// The peer may send the next request as soon as it reads this frame.
		t.release(response.ID, pending.ticket)
	}
	data = append(data, '\n')
	for len(data) > 0 {
		n, err := t.conn.Write(data)
		written += n
		if err == nil && n == 0 {
			err = io.ErrShortWrite
		}
		if err != nil {
			if written > 0 {
				// The peer holds part of a frame. Another frame written after it
				// would join the cut one into a line the peer cannot decode, so
				// this stream accepts no further frames.
				t.mu.Lock()
				t.closed = true
				t.mu.Unlock()
			}
			return err
		}
		data = data[n:]
	}
	if pending.delivery != nil {
		pending.delivery.sent.Store(true)
	}
	return nil
}

func (t *Transport) Close() error {
	t.mu.Lock()
	t.closed = true
	t.cohortEpoch++
	if t.cohortTimer != nil {
		t.cohortTimer.Stop()
		t.cohortTimer = nil
	}
	if t.cohortReady != nil {
		close(t.cohortReady.ready)
		t.cohortReady = nil
	}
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

func (t *Transport) pin(request mcp.Request, ctx context.Context, release func(sent bool)) error {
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
