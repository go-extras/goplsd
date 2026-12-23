// Package mcprelay keeps an MCP client connected while the goplsd service
// restarts.
//
// A client starts one stdio process and does not start it again when it ends.
// The relay therefore outlives the service connection. It opens the next one,
// repeats the initialization and sends unanswered requests again. This is safe
// because no goplsd tool changes files.
package mcprelay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
)

const (
	// holdTime is how long a request waits for the service. It covers a restart
	// and the 10 seconds after which launchd starts a crashed service again.
	holdTime = 20 * time.Second
	// maxHeld is what one service connection admits at once.
	maxHeld = 8
	// maxLosses stops a request that ends the service from ending it forever.
	maxLosses = 2
	// stopGrace is the time between the last answers of a service that stops
	// and the end of its connections.
	stopGrace = 2 * time.Second

	openTime      = 10 * time.Second
	firstDelay    = 100 * time.Millisecond
	longestDelay  = 5 * time.Second
	stableTime    = 10 * time.Second
	initializeKey = `"goplsd-relay-initialize"`
)

// ErrPermanent marks an error of Open that another attempt cannot repair.
var ErrPermanent = errors.New("the goplsd service does not accept this launcher")

// A Link is one connection to the service.
type Link struct {
	Conn   net.Conn
	Reader *bufio.Reader
	// Companion, if set, runs next to the connection and ends with it.
	Companion func(context.Context)
}

// Open connects to the service.
type Open func(context.Context) (Link, error)

type envelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// frame is a message with an ID that the relay has replaced.
type frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// A call is a request of the client that has no answer yet.
type call struct {
	key    string
	id     json.RawMessage
	method string
	line   []byte
	params json.RawMessage
	order  uint64
	link   *link // nil while the call waits for a connection
	losses int
	expiry *time.Timer
}

type link struct {
	Link
	writeMu sync.Mutex
}

// A question is a request of the service that the client has not answered. The
// client sees an ID of the relay, because two services can use the same one.
type question struct {
	id, shown json.RawMessage
	link      *link
}

type relay struct {
	open   Open
	cancel context.CancelCauseFunc

	outMu sync.Mutex
	out   io.Writer

	mu          sync.Mutex
	link        *link
	calls       map[string]*call
	order       uint64
	initialize  json.RawMessage // parameters of the accepted initialization
	initialized []byte
	questions   map[string]question
	asked       uint64
	away        bool // the last connection has ended
	ended       bool // the client has closed its side
}

// Run forwards messages until the client closes in, ctx ends or the service
// refuses the launcher. An error of the first connection is final: the client
// should show it.
func Run(parent context.Context, in io.Reader, out io.Writer, open Open) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	r := &relay{open: open, cancel: cancel, out: out, calls: make(map[string]*call), questions: make(map[string]question)}
	defer r.stopTimers()
	next, err := open(ctx)
	if err != nil {
		return err
	}
	// A blocked read of in cannot be interrupted, so nothing waits for it.
	go r.readClient(in)
	delay := firstDelay
	for {
		started := time.Now()
		if err := r.serve(ctx, next); err != nil {
			return err
		}
		if ended, err := r.finished(ctx); ended {
			return err
		}
		if time.Since(started) >= stableTime {
			delay = firstDelay
		}
		for {
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
			delay = min(2*delay, longestDelay)
			if ended, err := r.finished(ctx); ended {
				return err
			}
			opening, done := context.WithTimeout(ctx, openTime)
			next, err = open(opening)
			done()
			if err == nil {
				break
			}
			if errors.Is(err, ErrPermanent) {
				return err
			}
		}
	}
}

func (r *relay) finished(ctx context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// An answer that did not reach the client is an error even if the client
	// has closed its side.
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return true, err
	}
	return r.ended || ctx.Err() != nil, nil
}

// serve uses one connection until it ends. An error means that another
// connection would not help.
func (r *relay) serve(parent context.Context, opened Link) error {
	ctx, cancel := context.WithCancel(parent)
	current := &link{Link: opened}
	var companions sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { r.closed(current.Conn.Close()) })
	defer func() {
		cancel()
		if stop() {
			r.closed(current.Conn.Close())
		}
		// An adoption that is still running would bring the connection back.
		companions.Wait()
		r.lost(current)
	}()
	if opened.Companion != nil {
		companions.Go(func() { opened.Companion(ctx) })
	}
	if ready, err := r.repeatInitialization(current); !ready {
		return err
	}
	// Read while the waiting requests are written, so that neither side blocks.
	companions.Go(func() { r.adopt(current) })
	for {
		line, err := readLine(current.Reader)
		if err != nil {
			return nil //nolint:nilerr // The next connection takes over.
		}
		r.fromService(current, line)
	}
}

// repeatInitialization tells a new connection what the client said to the
// first one. The client has the answer already. An error means that the service
// refuses this client.
func (r *relay) repeatInitialization(current *link) (ready bool, refused error) {
	r.mu.Lock()
	params := r.initialize
	r.mu.Unlock()
	if params == nil {
		return true, nil
	}
	if current.Conn.SetDeadline(time.Now().Add(openTime)) != nil {
		return false, nil
	}
	if current.write(slices.Concat([]byte(`{"jsonrpc":"2.0","id":`+initializeKey+`,"method":"initialize","params":`), params, []byte("}\n"))) != nil {
		return false, nil
	}
	for {
		line, err := readLine(current.Reader)
		if err != nil {
			return false, nil //nolint:nilerr // The next connection tries again.
		}
		var m envelope
		if json.Unmarshal(line, &m) != nil || string(m.ID) != initializeKey {
			continue
		}
		if len(m.Error) == 0 {
			return current.Conn.SetDeadline(time.Time{}) == nil, nil
		}
		if failed := failureOf(m.Error); failed.Data.Retryable || failed.Data.Code == contract.CodeCancelled {
			return false, nil
		}
		return false, fmt.Errorf("%w: initialize: %s", ErrPermanent, failureOf(m.Error).Message)
	}
}

// adopt makes the connection current and sends what waited for it.
func (r *relay) adopt(current *link) {
	// Later messages of the client, such as a cancellation, stay behind the
	// requests that they refer to.
	current.writeMu.Lock()
	defer current.writeMu.Unlock()
	r.mu.Lock()
	r.link, r.away = current, false
	var lines [][]byte
	repeated := r.initialize != nil && r.initialized != nil
	if repeated {
		lines = append(lines, r.initialized)
	}
	waiting := make([]*call, 0, len(r.calls))
	for _, c := range r.calls {
		if c.link == nil {
			waiting = append(waiting, c)
		}
	}
	slices.SortFunc(waiting, func(a, b *call) int { return cmp.Compare(a.order, b.order) })
	for _, c := range waiting {
		c.link = current
		if c.expiry != nil {
			c.expiry.Stop()
		}
		lines = append(lines, c.line)
	}
	ended := r.ended
	r.mu.Unlock()
	for _, line := range lines {
		if _, err := current.Conn.Write(line); err != nil {
			r.closed(current.Conn.Close())
			return
		}
	}
	if ended {
		r.closed(current.closeWrite())
	}
	if repeated {
		// The service can be another version now.
		r.toClient([]byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}` + "\n"))
	}
}

// lost makes the unanswered requests of a connection wait for the next one.
func (r *relay) lost(current *link) {
	var failed []*call
	r.mu.Lock()
	r.link, r.away = nil, true
	maps.DeleteFunc(r.questions, func(_ string, q question) bool { return q.link == current })
	for _, c := range r.calls {
		if c.link != current {
			continue
		}
		c.link = nil
		c.losses++
		if c.expiry != nil {
			c.expiry.Stop()
		}
		if c.losses >= maxLosses || c.method == "ping" {
			delete(r.calls, c.key)
			failed = append(failed, c)
			continue
		}
		r.hold(c)
	}
	ended := r.ended
	r.mu.Unlock()
	if ended {
		return
	}
	for _, c := range failed {
		if c.method == "ping" {
			r.refuseAway(c)
			continue
		}
		r.refuse(c, contract.CodeBackendFailure, "The goplsd service stopped twice while it worked on this call. Do not repeat it. Run `goplsd status --json` to see the state of the service.")
	}
}

func (r *relay) hold(c *call) {
	c.expiry = time.AfterFunc(holdTime, func() {
		r.mu.Lock()
		expired := r.calls[c.key] == c && c.link == nil
		if expired {
			delete(r.calls, c.key)
		}
		r.mu.Unlock()
		if expired {
			r.refuseAway(c)
		}
	})
}

func (r *relay) stopTimers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if c.expiry != nil {
			c.expiry.Stop()
		}
	}
	clear(r.calls)
}

func (r *relay) readClient(in io.Reader) {
	reader := bufio.NewReaderSize(in, bridge.MaxFrame+1)
	for {
		line, err := readLine(reader)
		if err != nil {
			r.clientEnded(err)
			return
		}
		r.fromClient(bytes.Clone(line))
	}
}

// clientEnded lets the service finish what the client has asked for.
func (r *relay) clientEnded(err error) {
	if !errors.Is(err, io.EOF) {
		r.cancel(err)
		return
	}
	r.mu.Lock()
	r.ended = true
	current, away := r.link, r.away
	r.mu.Unlock()
	if away {
		r.cancel(nil)
	}
	if current == nil {
		return // adopt closes the first connection after the last request
	}
	current.writeMu.Lock()
	defer current.writeMu.Unlock()
	r.closed(current.closeWrite())
}

func (r *relay) fromClient(line []byte) {
	var m envelope
	if err := json.Unmarshal(line, &m); err != nil {
		m = envelope{} // the service answers a message that is not valid
	}
	r.mu.Lock()
	current := r.link
	switch {
	case m.Method != "" && len(m.ID) != 0:
		r.order++
		c := &call{key: keyOf(m.ID), id: m.ID, method: m.Method, params: m.Params, line: line, order: r.order, link: current}
		if current == nil && (len(r.calls) >= maxHeld || m.Method == "ping") {
			r.mu.Unlock()
			r.refuseAway(c)
			return
		}
		r.calls[c.key] = c
		if current == nil {
			r.hold(c)
		}
	case m.Method == "notifications/initialized":
		r.initialized = line
	case m.Method == "notifications/cancelled":
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(m.Params, &params) == nil {
			r.forget(keyOf(params.RequestID))
		}
	case m.Method == "" && len(m.ID) != 0:
		key := keyOf(m.ID)
		q, ok := r.questions[key]
		delete(r.questions, key)
		if !ok {
			r.mu.Unlock()
			return // for an earlier service
		}
		line = r.encode(frame{ID: q.id, Result: m.Result, Error: m.Error})
	}
	r.mu.Unlock()
	if current != nil && current.write(line) != nil {
		// The reader of the connection notices the end and keeps the request.
		r.closed(current.Conn.Close())
	}
}

func (r *relay) fromService(current *link, line []byte) {
	var m envelope
	if err := json.Unmarshal(line, &m); err != nil {
		m = envelope{}
	}
	switch {
	case m.Method != "" && len(m.ID) != 0:
		r.mu.Lock()
		r.asked++
		id := json.RawMessage(fmt.Sprintf(`"goplsd-relay-%d"`, r.asked))
		r.questions[keyOf(id)] = question{id: m.ID, shown: id, link: current}
		r.mu.Unlock()
		line = r.encode(frame{ID: id, Method: m.Method, Params: m.Params})
	case m.Method == "notifications/cancelled":
		line = r.withdrawn(current, m, line)
	case m.Method == "" && len(m.ID) != 0:
		key := keyOf(m.ID)
		r.mu.Lock()
		if c := r.calls[key]; c != nil && failureOf(m.Error).Data.Code == contract.CodeCancelled {
			// The client did not cancel the request, or the relay would not
			// know it anymore. The service gives it up when it stops.
			r.doubt(c, bytes.Clone(line))
			r.mu.Unlock()
			return
		} else if c := r.forget(key); c != nil && c.method == "initialize" && len(m.Error) == 0 {
			r.initialize = c.params
		}
		r.mu.Unlock()
	}
	r.toClient(line)
}

// withdrawn translates the ID in a cancellation of a service's own request.
func (r *relay) withdrawn(current *link, m envelope, line []byte) []byte {
	var params map[string]json.RawMessage
	if json.Unmarshal(m.Params, &params) != nil {
		return line
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, q := range r.questions {
		if q.link != current || keyOf(q.id) != keyOf(params["requestId"]) {
			continue
		}
		delete(r.questions, key)
		params["requestId"] = q.shown
		if raw, err := json.Marshal(params); err == nil {
			return r.encode(frame{Method: m.Method, Params: raw})
		}
	}
	return line
}

func (r *relay) encode(message frame) []byte {
	message.JSONRPC = "2.0"
	data, err := json.Marshal(message)
	if err != nil {
		r.cancel(err)
	}
	return append(data, '\n')
}

func failureOf(raw json.RawMessage) (failed wireError) {
	if len(raw) == 0 || json.Unmarshal(raw, &failed) != nil {
		return wireError{}
	}
	return failed
}

// doubt holds the answer to a request that the service gave up. If the
// connection ends, the next one gets the request.
func (r *relay) doubt(c *call, line []byte) {
	asked := c.link
	c.expiry = time.AfterFunc(stopGrace, func() {
		r.mu.Lock()
		final := r.calls[c.key] == c && c.link == asked
		if final {
			delete(r.calls, c.key)
		}
		r.mu.Unlock()
		if final {
			r.toClient(line)
		}
	})
}

func (r *relay) forget(key string) *call {
	c := r.calls[key]
	if c != nil && c.expiry != nil {
		c.expiry.Stop()
	}
	delete(r.calls, key)
	return c
}

func (r *relay) refuseAway(c *call) {
	if c.method == "ping" {
		r.answer(response{ID: c.id, Result: struct{}{}})
		return
	}
	r.refuse(c, contract.CodeNotReady, "The goplsd service is restarting or stopped, and the connection waits for it. Repeat the same call. If this lasts longer than a minute, run `goplsd status --json` or `goplsd daemon start`.")
}

func (r *relay) refuse(c *call, code contract.Code, text string) {
	failure := contract.NewError(code, contract.Identity{}, nil).Data()
	failure.Message = text
	failure.Retryable = code == contract.CodeNotReady
	if failure.Retryable {
		failure.RetryAfterMillis = time.Second.Milliseconds()
	}
	if c.method == "tools/call" {
		r.answer(response{ID: c.id, Result: &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}, Meta: mcp.Meta{contract.ErrorMetadataKey: failure}}})
		return
	}
	r.answer(response{ID: c.id, Error: &wireError{Code: -32603, Message: text, Data: failure}})
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int              `json:"code"`
	Message string           `json:"message"`
	Data    contract.Failure `json:"data"`
}

func (r *relay) answer(value response) {
	value.JSONRPC = "2.0"
	data, err := json.Marshal(value)
	if err != nil {
		r.cancel(err)
		return
	}
	r.toClient(append(data, '\n'))
}

func (r *relay) toClient(line []byte) {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if _, err := r.out.Write(line); err != nil {
		r.cancel(err)
	}
}

// closed ends the relay if a connection cannot be closed.
func (r *relay) closed(err error) {
	if err != nil && !errors.Is(err, net.ErrClosed) {
		r.cancel(err)
	}
}

func (l *link) write(line []byte) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	_, err := l.Conn.Write(line)
	return err
}

func (l *link) closeWrite() error {
	closer, ok := l.Conn.(interface{ CloseWrite() error })
	if !ok {
		return l.Conn.Close()
	}
	// The service may have closed the connection already.
	if err := closer.CloseWrite(); !errors.Is(err, syscall.ENOTCONN) {
		return err
	}
	return nil
}

// readLine returns a line that is valid until the next read.
func readLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, errors.New("MCP message exceeds the size limit")
	}
	return line, err
}

// keyOf treats different spellings of a string as one request ID.
func keyOf(id json.RawMessage) string {
	var text string
	if json.Unmarshal(id, &text) == nil {
		return "s" + text
	}
	return "n" + string(id)
}
