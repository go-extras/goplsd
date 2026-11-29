package feasibility

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	stock "github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
)

const (
	keeperMaxFrame     = 4 << 20
	keeperMaxHeader    = 8 << 10
	keeperMaxPending   = 128
	keeperWriteTimeout = 5 * time.Second
	keeperCloseTimeout = 5 * time.Second
	keeperJoinTimeout  = 2 * time.Second
	keeperInitialTitle = "diagnosing initial workspace load"
)

type keeperMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *keeperRPCError `json:"error,omitempty"`
}

type keeperRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *keeperRPCError) Error() string {
	return fmt.Sprintf("JSON-RPC %d: %s", e.Code, e.Message)
}

// keeper is a fixture client, not the production LSP adapter. Its progress
// observation proves completion of an initial-load attempt, not load success.
type keeper struct {
	SessionID string
	DebugAddr string
	Root      string
	Handle    stock.Handle
	adapter   *stock.Adapter

	conn    net.Conn
	record  func(string, any)
	options map[string]any
	writes  chan struct{}
	done    chan struct{}

	mu          sync.Mutex
	nextID      int64
	pending     map[string]chan keeperMessage
	readErr     error
	progress    map[string]string
	initialDone chan struct{}
	initialOnce sync.Once
	initialErr  error

	closeMu  sync.Mutex
	closed   bool
	closeErr error
}

func connectKeeper(ctx context.Context, address, root string, adapter *stock.Adapter, identity contract.Identity, environment map[string]string, record func(string, any)) (*keeper, error) {
	network := "tcp"
	if prefix, value, ok := strings.Cut(address, ";"); ok {
		if prefix != "tcp" && prefix != "unix" {
			return nil, fmt.Errorf("unsupported keeper network %q", prefix)
		}
		network, address = prefix, value
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve keeper root: %w", err)
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("dial keeper: %w", err)
	}
	k := newKeeper(conn, absoluteRoot, environment, record)
	if err := k.initialize(ctx, adapter, identity); err != nil {
		cleanupErr := k.stopTransport()
		return nil, errors.Join(err, cleanupErr)
	}
	return k, nil
}

func newKeeper(conn net.Conn, root string, environment map[string]string, record func(string, any)) *keeper {
	k := &keeper{
		Root: root, conn: conn, record: record,
		options: map[string]any{
			"env": maps.Clone(environment), "verboseWorkDoneProgress": true,
			"telemetryPrompt": false,
		},
		writes: make(chan struct{}, 1), done: make(chan struct{}),
		pending:  make(map[string]chan keeperMessage),
		progress: make(map[string]string), initialDone: make(chan struct{}),
	}
	go k.readLoop()
	return k
}

func (k *keeper) initialize(ctx context.Context, adapter *stock.Adapter, identity contract.Identity) error {
	k.adapter = adapter
	params := map[string]any{
		"processId":             os.Getpid(),
		"clientInfo":            map[string]any{"name": "goplsd-feasibility"},
		"rootUri":               keeperFileURI(k.Root),
		"workspaceFolders":      k.workspaceFolders(),
		"initializationOptions": k.options,
		"capabilities": map[string]any{
			"window": map[string]any{"workDoneProgress": true},
			"workspace": map[string]any{
				"configuration": true, "workspaceFolders": true,
				"didChangeWatchedFiles": map[string]any{"dynamicRegistration": false},
			},
		},
	}
	handle, err := adapter.Initialize(ctx, identity, k, params)
	if err != nil {
		return err
	}
	k.Handle, k.SessionID = handle, handle.SessionID
	endpoints, ready, err := adapter.Discovery().Snapshot()
	if err != nil || !ready {
		adapter.RetireSession(handle)
		return errors.New("adapter discovery changed during keeper initialization")
	}
	k.DebugAddr = endpoints.Debug
	k.trace("adapter.lsp_initialized", map[string]any{"handle": handle, "identity": identity})
	return nil
}

func keeperFileURI(path string) string {
	path = filepath.ToSlash(path)
	var host string
	if rest, ok := strings.CutPrefix(path, "//"); ok {
		host, path, _ = strings.Cut(rest, "/")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Host: host, Path: path}).String()
}

func (k *keeper) workspaceFolders() []map[string]string {
	return []map[string]string{{"uri": keeperFileURI(k.Root), "name": filepath.Base(k.Root)}}
}

func (k *keeper) trace(label string, payload any) {
	if k.record != nil {
		k.record(label, map[string]any{"root": k.Root, "payload": payload})
	}
}

// Call and Notify expose this exact fixture-owned connection to the production
// adapter. Framing and callback handling remain the keeper transport's concern.
func (k *keeper) Call(ctx context.Context, method string, params, result any) error {
	return k.call(ctx, method, params, result)
}

func (k *keeper) Notify(ctx context.Context, method string, params any) error {
	return k.notify(ctx, method, params)
}

func (k *keeper) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k.mu.Lock()
	if k.readErr != nil {
		err := k.readErr
		k.mu.Unlock()
		return fmt.Errorf("keeper unavailable: %w", err)
	}
	if len(k.pending) >= keeperMaxPending {
		k.mu.Unlock()
		return errors.New("keeper fixture pending-request limit reached")
	}
	k.nextID++
	id := strconv.FormatInt(k.nextID, 10)
	reply := make(chan keeperMessage, 1)
	k.pending[id] = reply
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.pending, id)
		k.mu.Unlock()
	}()

	request := map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params,
	}
	if err := k.write(ctx, request); err != nil {
		return fmt.Errorf("send %s: %w", method, err)
	}
	select {
	case response := <-reply:
		if err := ctx.Err(); err != nil {
			return err
		}
		if response.Error != nil {
			return fmt.Errorf("%s: %w", method, response.Error)
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(response.Result, result); err != nil {
			return fmt.Errorf("decode %s result: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		// Abandon this response; this is not evidence of backend interruption.
		k.trace("lsp.request.abandoned", map[string]any{"id": id, "method": method, "reason": ctx.Err().Error()})
		return ctx.Err()
	case <-k.done:
		return fmt.Errorf("%s: %w", method, k.readerError())
	}
}

func (k *keeper) notify(ctx context.Context, method string, params any) error {
	return k.write(ctx, map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (k *keeper) write(ctx context.Context, message any) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode LSP message: %w", err)
	}
	if len(payload) > keeperMaxFrame {
		return errors.New("outgoing LSP frame exceeds fixture limit")
	}
	select {
	case k.writes <- struct{}{}:
		defer func() { <-k.writes }()
	case <-ctx.Done():
		return ctx.Err()
	case <-k.done:
		return k.readerError()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(keeperWriteTimeout)
	if requested, ok := ctx.Deadline(); ok && requested.Before(deadline) {
		deadline = requested
	}
	if err := k.conn.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("set keeper write deadline: %w", err)
	}
	frame := append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(payload)), payload...)
	for len(frame) > 0 {
		n, err := k.conn.Write(frame)
		if err != nil {
			return errors.Join(fmt.Errorf("write LSP frame: %w", err), closeKeeperConnection(k.conn))
		}
		if n == 0 {
			return errors.Join(io.ErrNoProgress, closeKeeperConnection(k.conn))
		}
		frame = frame[n:]
	}
	k.trace("lsp.send", json.RawMessage(payload))
	return nil
}

func readKeeperFrame(reader *bufio.Reader) ([]byte, error) {
	length, headerBytes := -1, 0
	for {
		line, err := reader.ReadSlice('\n')
		headerBytes += len(line)
		if headerBytes > keeperMaxHeader || errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("LSP header exceeds fixture limit")
		}
		if err != nil {
			return nil, fmt.Errorf("read LSP header: %w", err)
		}
		if !bytes.HasSuffix(line, []byte("\r\n")) {
			return nil, errors.New("LSP header requires CRLF")
		}
		if len(line) == 2 {
			break
		}
		name, value, ok := strings.Cut(strings.TrimSuffix(string(line), "\r\n"), ":")
		if !ok {
			return nil, errors.New("malformed LSP header")
		}
		if strings.EqualFold(name, "Content-Length") {
			if length >= 0 {
				return nil, errors.New("duplicate LSP Content-Length")
			}
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 || length > keeperMaxFrame {
				return nil, errors.New("invalid or oversized LSP Content-Length")
			}
		}
	}
	if length < 0 {
		return nil, errors.New("missing LSP Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, fmt.Errorf("read LSP body: %w", err)
	}
	return body, nil
}

func (k *keeper) readLoop() {
	var terminal error
	defer func() {
		terminal = errors.Join(terminal, closeKeeperConnection(k.conn))
		k.mu.Lock()
		k.readErr = terminal
		k.mu.Unlock()
		close(k.done)
	}()
	reader := bufio.NewReaderSize(k.conn, keeperMaxHeader)
	for {
		body, err := readKeeperFrame(reader)
		if err != nil {
			terminal = err
			return
		}
		var message keeperMessage
		if err := json.Unmarshal(body, &message); err != nil {
			terminal = fmt.Errorf("decode LSP envelope: %w", err)
			return
		}
		if message.JSONRPC != "2.0" {
			terminal = errors.New("unexpected LSP JSON-RPC version")
			return
		}
		k.trace("lsp.receive", json.RawMessage(body))
		if message.Method != "" {
			if len(message.ID) == 0 {
				k.notification(message)
			} else if err := k.respond(message); err != nil {
				terminal = err
				return
			}
			continue
		}
		if len(message.ID) == 0 || (len(message.Result) == 0 && message.Error == nil) {
			terminal = errors.New("invalid LSP response envelope")
			return
		}
		k.mu.Lock()
		reply := k.pending[string(message.ID)]
		k.mu.Unlock()
		if reply != nil {
			select {
			case reply <- message:
			default:
				terminal = errors.New("duplicate LSP response")
				return
			}
		}
	}
}

func (k *keeper) respond(message keeperMessage) error {
	var result any
	var rpcError *keeperRPCError
	switch message.Method {
	case "workspace/configuration":
		var params struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(message.Params, &params); err != nil {
			rpcError = &keeperRPCError{Code: -32602, Message: "invalid configuration parameters"}
		} else {
			values := make([]any, len(params.Items))
			for index := range values {
				values[index] = k.options
			}
			result = values
		}
	case "window/workDoneProgress/create":
		result = nil
	case "workspace/workspaceFolders":
		result = k.workspaceFolders()
	case "workspace/applyEdit":
		result = map[string]any{"applied": false, "failureReason": "the feasibility keeper does not apply edits"}
	default:
		rpcError = &keeperRPCError{Code: -32601, Message: "method not supported by feasibility keeper"}
	}
	response := map[string]any{"jsonrpc": "2.0", "id": message.ID}
	if rpcError != nil {
		response["error"] = rpcError
	} else {
		response["result"] = result
	}
	ctx, cancel := context.WithTimeout(context.Background(), keeperWriteTimeout)
	defer cancel()
	return k.write(ctx, response)
}

func (k *keeper) notification(message keeperMessage) {
	if message.Method == "window/showMessage" {
		var params struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(message.Params, &params) == nil && params.Type == 1 &&
			strings.HasPrefix(params.Message, "Error loading workspace folders") {
			k.mu.Lock()
			k.initialErr = errors.New(params.Message)
			k.mu.Unlock()
		}
		return
	}
	if message.Method != "$/progress" {
		return
	}
	var params struct {
		Token json.RawMessage `json:"token"`
		Value struct {
			Kind    string `json:"kind"`
			Title   string `json:"title"`
			Message string `json:"message"`
		} `json:"value"`
	}
	if err := json.Unmarshal(message.Params, &params); err != nil {
		k.trace("lsp.progress.invalid", map[string]any{"error": err.Error()})
		return
	}
	key := string(params.Token)
	k.mu.Lock()
	if params.Value.Kind == "begin" {
		k.progress[key] = params.Value.Title
	}
	title := k.progress[key]
	if params.Value.Kind == "end" {
		delete(k.progress, key)
	}
	k.mu.Unlock()
	if params.Value.Kind == "end" && title == keeperInitialTitle {
		k.trace("lsp.initial_load.attempt_complete", map[string]any{
			"title": title, "message": params.Value.Message, "load_success_established": false,
		})
		k.initialOnce.Do(func() { close(k.initialDone) })
	}
}

func (k *keeper) awaitInitialLoad(ctx context.Context) error {
	select {
	case <-k.initialDone:
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.initialErr
	case <-k.done:
		return fmt.Errorf("initial workspace load interrupted: %w", k.readerError())
	case <-ctx.Done():
		return fmt.Errorf("initial workspace load attempt did not complete: %w", ctx.Err())
	}
}

func (k *keeper) readerError() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readErr == nil {
		return io.ErrClosedPipe
	}
	return k.readErr
}

func closeKeeperConnection(conn net.Conn) error {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func (k *keeper) stopTransport() error {
	closeErr := closeKeeperConnection(k.conn)
	select {
	case <-k.done:
		return closeErr
	case <-time.After(keeperJoinTimeout):
		return errors.Join(closeErr, errors.New("keeper reader did not terminate after transport close"))
	}
}

func (k *keeper) close(ctx context.Context) error {
	k.closeMu.Lock()
	defer k.closeMu.Unlock()
	if k.closed {
		return k.closeErr
	}
	k.closed = true
	if k.adapter != nil {
		k.adapter.RetireSession(k.Handle)
	}
	select {
	case <-k.done:
		k.closeErr = k.readerError()
		return k.closeErr
	default:
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, keeperCloseTimeout)
	defer cancel()
	shutdownErr := k.call(shutdownCtx, "shutdown", nil, nil)
	var exitErr error
	if shutdownErr == nil {
		// Sending exit after a failed shutdown can terminate the shared backend.
		exitErr = k.notify(shutdownCtx, "exit", nil)
	}
	k.closeErr = errors.Join(shutdownErr, exitErr, k.stopTransport())
	k.trace("lsp.closed", map[string]any{
		"shutdown_completed": shutdownErr == nil, "exit_sent": shutdownErr == nil && exitErr == nil,
		"reader_joined": keeperDone(k.done),
	})
	return k.closeErr
}

func keeperDone(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestKeeperFraming(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		body  string
		err   string
	}{
		{name: "valid", input: "Content-Length: 2\r\n\r\n{}", body: "{}"},
		{name: "extra header", input: "Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: 2\r\n\r\n{}", body: "{}"},
		{name: "case insensitive", input: "content-length: 2\r\n\r\n{}", body: "{}"},
		{name: "missing length", input: "\r\n", err: "missing LSP Content-Length"},
		{name: "duplicate length", input: "Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}", err: "duplicate"},
		{name: "negative length", input: "Content-Length: -1\r\n\r\n", err: "invalid or oversized"},
		{name: "oversized body", input: "Content-Length: 4194305\r\n\r\n", err: "invalid or oversized"},
		{name: "non numeric", input: "Content-Length: two\r\n\r\n", err: "invalid or oversized"},
		{name: "malformed header", input: "Content-Length 2\r\n\r\n{}", err: "malformed"},
		{name: "bare newline", input: "Content-Length: 2\n\n{}", err: "requires CRLF"},
		{name: "oversized header", input: strings.Repeat("x", keeperMaxHeader+1), err: "header exceeds"},
		{name: "truncated body", input: "Content-Length: 3\r\n\r\n{}", err: "read LSP body"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			body, err := readKeeperFrame(bufio.NewReaderSize(strings.NewReader(test.input), keeperMaxHeader))
			if test.err != "" {
				c.Assert(err, qt.IsNotNil)
				c.Assert(err.Error(), qt.Contains, test.err)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(string(body), qt.Equals, test.body)
		})
	}
}

func TestKeeperCallbacksWhileRequestPending(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	k := newKeeper(client, t.TempDir(), map[string]string{"GOWORK": "off"}, nil)
	t.Cleanup(func() {
		c.Check(closeKeeperConnection(peer), qt.IsNil)
		c.Check(k.stopTransport(), qt.IsNil)
	})
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- keeperCallbackPeer(peer)
	}()
	var response struct {
		OK bool `json:"ok"`
	}
	c.Assert(k.call(ctx, "fixture/query", map[string]any{}, &response), qt.IsNil)
	c.Assert(response.OK, qt.IsTrue)
	c.Assert(k.awaitInitialLoad(ctx), qt.IsNil)
	select {
	case err := <-serverResult:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		c.Fatal("fixture peer did not finish", ctx.Err())
	}
}

func keeperCallbackPeer(conn net.Conn) error {
	reader := bufio.NewReaderSize(conn, keeperMaxHeader)
	body, err := readKeeperFrame(reader)
	if err != nil {
		return err
	}
	var request keeperMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	callback := map[string]any{
		"jsonrpc": "2.0", "id": "server-configuration", "method": "workspace/configuration",
		"params": map[string]any{"items": []any{map[string]any{"section": "gopls"}}},
	}
	if err := writeKeeperTestFrame(conn, callback); err != nil {
		return err
	}
	body, err = readKeeperFrame(reader)
	if err != nil {
		return err
	}
	var reply struct {
		ID     string           `json:"id"`
		Result []map[string]any `json:"result"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return err
	}
	if reply.ID != "server-configuration" || len(reply.Result) != 1 ||
		reply.Result[0]["verboseWorkDoneProgress"] != true {
		return errors.New("callback response did not preserve ID and configuration")
	}
	for _, value := range []map[string]any{
		{"kind": "begin", "title": keeperInitialTitle},
		{"kind": "end", "message": "Done."},
	} {
		if err := writeKeeperTestFrame(conn, map[string]any{
			"jsonrpc": "2.0", "method": "$/progress",
			"params": map[string]any{"token": "initial-load", "value": value},
		}); err != nil {
			return err
		}
	}
	return writeKeeperTestFrame(conn, map[string]any{
		"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"ok": true},
	})
}

func TestKeeperFailedShutdownNeverSendsExit(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	k := newKeeper(client, t.TempDir(), nil, nil)
	t.Cleanup(func() {
		c.Check(closeKeeperConnection(peer), qt.IsNil)
		c.Check(k.stopTransport(), qt.IsNil)
	})
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- keeperRejectShutdownPeer(peer)
	}()
	err := k.close(ctx)
	c.Assert(err, qt.IsNotNil)
	c.Assert(err.Error(), qt.Contains, "shutdown rejected")
	c.Assert(keeperDone(k.done), qt.IsTrue)
	select {
	case err := <-serverResult:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		c.Fatal("shutdown peer did not finish", ctx.Err())
	}
}

func keeperRejectShutdownPeer(conn net.Conn) error {
	reader := bufio.NewReaderSize(conn, keeperMaxHeader)
	body, err := readKeeperFrame(reader)
	if err != nil {
		return err
	}
	var request keeperMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	if request.Method != "shutdown" {
		return fmt.Errorf("unexpected shutdown method %q", request.Method)
	}
	if err := writeKeeperTestFrame(conn, map[string]any{
		"jsonrpc": "2.0", "id": request.ID,
		"error": keeperRPCError{Code: -32603, Message: "shutdown rejected"},
	}); err != nil {
		return err
	}
	if body, err := readKeeperFrame(reader); err == nil {
		return fmt.Errorf("unexpected frame after rejected shutdown: %s", body)
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func writeKeeperTestFrame(conn net.Conn, message any) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	frame := append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(body)), body...)
	_, err = conn.Write(frame)
	return err
}
