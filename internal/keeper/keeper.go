// Package keeper implements the disk-only LSP client owned by a retained context.
package keeper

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
	"time"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
)

const (
	maxFrame     = 4 << 20
	maxHeader    = 8 << 10
	maxPending   = 128
	writeTimeout = 5 * time.Second
	closeTimeout = 5 * time.Second
	joinTimeout  = 2 * time.Second
	initialTitle = "diagnosing initial workspace load"
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("JSON-RPC %d: %s", e.Code, e.Message)
}

// Watcher owns dynamic filesystem registration. Methods must be bounded and may
// not call back into this connection: callbacks are processed in wire order.
type Watcher interface {
	Register(string, json.RawMessage) error
	Unregister(string) error
}

type Options struct {
	Identity    contract.Identity
	Root        string
	Roots       []string
	Environment map[string]string
	Settings    map[string]any
	Watcher     Watcher
}

type FileEvent struct {
	URI  string `json:"uri"`
	Type int    `json:"type"`
}

// Client owns exactly one framed connection, reader and callback namespace.
type Client struct {
	root          string
	roots         []string
	identity      contract.Identity
	handle        backend.Handle
	watcher       Watcher
	registrations map[string]struct{}
	adapter       *backend.Adapter

	conn    net.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	options map[string]any
	writes  chan struct{}
	done    chan struct{}

	mu            sync.Mutex
	nextID        int64
	pending       map[string]chan message
	readErr       error
	progress      map[string]string
	initialDone   chan struct{}
	initialOnce   sync.Once
	initialErr    error
	initialResult error // frozen under mu before initialDone is closed

	closeMu  sync.Mutex
	closed   bool
	closeErr error
}

// New takes ownership of conn and snapshots mutable configuration. The caller
// must Initialize and Close it; failure never leaves an unowned reader running.
func New(conn net.Conn, options Options) (*Client, error) {
	if conn == nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, options.Identity, nil)
	}
	if !filepath.IsAbs(options.Root) || options.Identity.BackendEpoch == 0 {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, options.Identity, closeConnection(conn))
	}
	raw, err := json.Marshal(options.Settings)
	if err != nil {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, options.Identity, errors.Join(err, closeConnection(conn)))
	}
	settings := make(map[string]any)
	if len(raw) > maxFrame {
		return nil, contract.NewError(contract.CodeResourceExhausted, options.Identity, closeConnection(conn))
	}
	if string(raw) != "null" {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return nil, errors.Join(err, closeConnection(conn))
		}
	}
	// The pinned native watcher survives server.Shutdown. Managed contexts use
	// client-owned subscriptions whose lifecycle we can close and account for.
	if watcher, ok := settings["fileWatcher"]; ok && watcher != "off" {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, options.Identity, closeConnection(conn))
	}
	settings["fileWatcher"] = "off"
	environment := maps.Clone(options.Environment)
	settings["env"] = environment
	settings["verboseWorkDoneProgress"] = true
	settings["telemetryPrompt"] = false
	roots := append([]string(nil), options.Roots...)
	if len(roots) == 0 {
		roots = []string{options.Root}
	}
	if len(roots) > 256 {
		return nil, contract.NewError(contract.CodeResourceExhausted, options.Identity, closeConnection(conn))
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			return nil, contract.NewError(contract.CodeInvalidConfiguration, options.Identity, closeConnection(conn))
		}
	}
	lifetime, cancel := context.WithCancel(context.Background())
	k := &Client{
		ctx: lifetime, cancel: cancel,
		root: options.Root, roots: roots, identity: options.Identity, conn: conn, options: settings,
		watcher: options.Watcher, registrations: make(map[string]struct{}),
		writes: make(chan struct{}, 1), done: make(chan struct{}),
		pending: make(map[string]chan message), progress: make(map[string]string), initialDone: make(chan struct{}),
	}
	go k.readLoop()
	return k, nil
}

func (k *Client) Handle() backend.Handle { k.mu.Lock(); defer k.mu.Unlock(); return k.handle }
func (k *Client) Done() <-chan struct{}  { return k.done }

// Abort interrupts an owned transport without sending shutdown/exit.
func (k *Client) Abort() {
	k.cancel()
	if err := closeConnection(k.conn); err != nil {
		k.mu.Lock()
		k.readErr = errors.Join(k.readErr, err)
		k.mu.Unlock()
	}
}
func (k *Client) Err() error {
	select {
	case <-k.done:
		return contract.NewError(contract.CodeBackendFailure, k.identity, k.readerError())
	default:
		return nil
	}
}

func (k *Client) Initialize(ctx context.Context, adapter *backend.Adapter) error {
	k.mu.Lock()
	k.adapter = adapter
	k.mu.Unlock()
	handle, err := adapter.Initialize(ctx, k.identity, k, k.initializeParams())
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.handle = handle
	k.mu.Unlock()
	// Transport termination may have retired an as-yet unpublished handle.
	// Never publish one obtained concurrently with that terminal cleanup.
	if err := k.ctx.Err(); err != nil {
		adapter.RetireSession(handle)
		return contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	_, ready, err := adapter.Discovery().Snapshot()
	if err != nil || !ready {
		adapter.RetireSession(handle)
		return errors.New("adapter discovery changed during keeper initialization")
	}
	return nil
}

// InitializeInProcess initializes a keeper whose connection is served by
// the embedded engine in this process. There is no backend process to
// identify, so no adapter is involved. It returns the session ID that
// gopls/handshake reports, which names the session's native MCP server.
func (k *Client) InitializeInProcess(ctx context.Context) (string, error) {
	var response json.RawMessage
	if err := k.Call(ctx, "initialize", k.initializeParams(), &response); err != nil {
		return "", contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	if err := k.Notify(ctx, "initialized", map[string]any{}); err != nil {
		return "", contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	var handshake struct {
		SessionID string `json:"sessionID"`
	}
	if err := k.Call(ctx, "gopls/handshake", map[string]any{}, &handshake); err != nil || handshake.SessionID == "" {
		return "", contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	return handshake.SessionID, nil
}

func (k *Client) initializeParams() map[string]any {
	return map[string]any{
		"processId":             os.Getpid(),
		"clientInfo":            map[string]any{"name": "goplsd-keeper"},
		"rootUri":               FileURI(k.root),
		"workspaceFolders":      k.workspaceFolders(),
		"initializationOptions": k.options,
		"capabilities": map[string]any{
			"window": map[string]any{"workDoneProgress": true},
			"workspace": map[string]any{
				"configuration": true, "workspaceFolders": true,
				"didChangeWatchedFiles": map[string]any{"dynamicRegistration": k.watcher != nil, "relativePatternSupport": k.watcher != nil},
			},
		},
	}
}

func FileURI(path string) string {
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

func (k *Client) workspaceFolders() []map[string]string {
	result := make([]map[string]string, 0, len(k.roots))
	for _, root := range k.roots {
		result = append(result, map[string]string{"uri": FileURI(root), "name": filepath.Base(root)})
	}
	return result
}

func (k *Client) Call(ctx context.Context, method string, params, result any) error {
	if err := k.call(ctx, method, params, result); err != nil {
		return contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	return nil
}

func (k *Client) Notify(ctx context.Context, method string, params any) error {
	if err := k.notify(ctx, method, params); err != nil {
		return contract.NewError(contract.CodeBackendFailure, k.identity, err)
	}
	return nil
}

func (k *Client) call(ctx context.Context, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k.mu.Lock()
	if k.readErr != nil {
		err := k.readErr
		k.mu.Unlock()
		return fmt.Errorf("keeper unavailable: %w", err)
	}
	if len(k.pending) >= maxPending {
		k.mu.Unlock()
		return errors.New("keeper pending-request limit reached")
	}
	k.nextID++
	id := strconv.FormatInt(k.nextID, 10)
	reply := make(chan message, 1)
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
		// A cancellation notification is best-effort, bounded, and refers only to
		// this connection's request ID. It is not evidence of server completion.
		cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		cancelErr := k.notify(cancelCtx, "$/cancelRequest", map[string]any{"id": json.RawMessage(id)})
		cancel()
		return errors.Join(ctx.Err(), cancelErr)
	case <-k.done:
		return fmt.Errorf("%s: %w", method, k.readerError())
	}
}

func (k *Client) notify(ctx context.Context, method string, params any) error {
	return k.write(ctx, map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (k *Client) write(ctx context.Context, message any) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode LSP message: %w", err)
	}
	if len(payload) > maxFrame {
		return errors.New("outgoing LSP frame exceeds limit")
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
	deadline := time.Now().Add(writeTimeout)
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
			return errors.Join(fmt.Errorf("write LSP frame: %w", err), closeConnection(k.conn))
		}
		if n == 0 {
			return errors.Join(io.ErrNoProgress, closeConnection(k.conn))
		}
		frame = frame[n:]
	}
	return nil
}

func readFrame(reader *bufio.Reader) ([]byte, error) {
	length, headerBytes := -1, 0
	for {
		line, err := reader.ReadSlice('\n')
		headerBytes += len(line)
		if headerBytes > maxHeader || errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("LSP header exceeds limit")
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
			if err != nil || length < 0 || length > maxFrame {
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

func (k *Client) readLoop() {
	var terminal error
	defer func() {
		k.cancel()
		k.retireHandle()
		terminal = errors.Join(terminal, closeConnection(k.conn))
		if k.watcher != nil {
			for id := range k.registrations {
				terminal = errors.Join(terminal, k.watcher.Unregister(id))
				delete(k.registrations, id)
			}
		}
		k.mu.Lock()
		k.readErr = errors.Join(k.readErr, terminal)
		k.mu.Unlock()
		close(k.done)
	}()
	reader := bufio.NewReaderSize(k.conn, maxHeader)
	for {
		body, err := readFrame(reader)
		if err != nil {
			terminal = err
			return
		}
		var message message
		if err := json.Unmarshal(body, &message); err != nil {
			terminal = fmt.Errorf("decode LSP envelope: %w", err)
			return
		}
		if message.JSONRPC != "2.0" {
			terminal = errors.New("unexpected LSP JSON-RPC version")
			return
		}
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

func (k *Client) respond(request message) error {
	var result any
	var failure *rpcError
	switch request.Method {
	case "workspace/configuration":
		var params struct {
			Items []struct {
				ScopeURI string `json:"scopeUri"`
				Section  string `json:"section"`
			} `json:"items"`
		}
		if json.Unmarshal(request.Params, &params) != nil || len(params.Items) > 256 {
			failure = &rpcError{Code: -32602, Message: "invalid configuration parameters"}
		} else {
			values := make([]any, len(params.Items))
			for index, item := range params.Items {
				if item.Section == "gopls" || item.Section == "" {
					values[index] = k.options
				}
			}
			result = values
		}
	case "window/workDoneProgress/create":
		var params struct {
			Token json.RawMessage `json:"token"`
		}
		if json.Unmarshal(request.Params, &params) != nil || !validToken(params.Token) {
			failure = &rpcError{Code: -32602, Message: "invalid progress token"}
		} else {
			k.mu.Lock()
			if len(k.progress) >= 1024 {
				failure = &rpcError{Code: -32603, Message: "progress limit exceeded"}
			} else if _, ok := k.progress[string(params.Token)]; ok {
				failure = &rpcError{Code: -32602, Message: "duplicate progress token"}
			} else {
				k.progress[string(params.Token)] = ""
			}
			k.mu.Unlock()
		}
	case "workspace/workspaceFolders":
		result = k.workspaceFolders()
	case "workspace/applyEdit":
		result = map[string]any{"applied": false, "failureReason": "disk-only keeper does not apply edits"}
	case "client/registerCapability":
		failure = k.register(request.Params)
	case "client/unregisterCapability":
		failure = k.unregister(request.Params)
	default:
		failure = &rpcError{Code: -32601, Message: "method not supported by keeper"}
	}
	response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	if failure != nil {
		response["error"] = failure
	} else {
		response["result"] = result
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	return k.write(ctx, response)
}

func validToken(token json.RawMessage) bool {
	var value any
	if len(token) > 256 || json.Unmarshal(token, &value) != nil {
		return false
	}
	switch value.(type) {
	case string, float64:
		return true
	default:
		return false
	}
}

func (k *Client) register(raw json.RawMessage) *rpcError {
	var params struct {
		Registrations []struct {
			ID      string          `json:"id"`
			Method  string          `json:"method"`
			Options json.RawMessage `json:"registerOptions"`
		} `json:"registrations"`
	}
	if k.watcher == nil {
		return &rpcError{Code: -32601, Message: "dynamic watching unavailable"}
	}
	if json.Unmarshal(raw, &params) != nil || len(params.Registrations) == 0 || len(k.registrations)+len(params.Registrations) > 256 {
		return &rpcError{Code: -32602, Message: "invalid registrations"}
	}
	seen := make(map[string]bool)
	for _, r := range params.Registrations {
		_, exists := k.registrations[r.ID]
		if r.ID == "" || len(r.ID) > 256 || r.Method != "workspace/didChangeWatchedFiles" || exists || seen[r.ID] {
			return &rpcError{Code: -32602, Message: "unsupported or duplicate registration"}
		}
		seen[r.ID] = true
	}
	var added []string
	for _, r := range params.Registrations {
		var err error
		if watcher, ok := k.watcher.(interface {
			RegisterContext(context.Context, string, json.RawMessage) error
		}); ok {
			err = watcher.RegisterContext(k.ctx, r.ID, r.Options)
		} else {
			err = k.watcher.Register(r.ID, r.Options)
		}
		if err != nil {
			for _, id := range added {
				if cleanupErr := k.watcher.Unregister(id); cleanupErr != nil {
					k.mu.Lock()
					k.initialErr = errors.Join(k.initialErr, cleanupErr)
					k.mu.Unlock()
				}
				delete(k.registrations, id)
			}
			return &rpcError{Code: -32602, Message: "watch registration refused"}
		}
		k.registrations[r.ID] = struct{}{}
		added = append(added, r.ID)
	}
	return nil
}

func (k *Client) unregister(raw json.RawMessage) *rpcError {
	type registration struct {
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	var params struct {
		Registrations []registration `json:"unregisterations"`
		Corrected     []registration `json:"unregistrations"`
	}
	if k.watcher == nil || json.Unmarshal(raw, &params) != nil {
		return &rpcError{Code: -32602, Message: "invalid unregistrations"}
	}
	registrations := append(append([]registration(nil), params.Registrations...), params.Corrected...)
	if len(registrations) > 256 {
		return &rpcError{Code: -32602, Message: "too many unregistrations"}
	}
	for _, r := range registrations {
		if r.Method != "workspace/didChangeWatchedFiles" {
			return &rpcError{Code: -32602, Message: "unsupported unregistration"}
		}
		if _, ok := k.registrations[r.ID]; !ok {
			continue
		}
		if err := k.watcher.Unregister(r.ID); err != nil {
			return &rpcError{Code: -32603, Message: "watch unregistration failed"}
		}
		delete(k.registrations, r.ID)
	}
	return nil
}

func (k *Client) NotifyChanges(ctx context.Context, events []FileEvent) error {
	if len(events) > 4096 {
		return contract.NewError(contract.CodeResourceExhausted, k.identity, nil)
	}
	return k.Notify(ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": events})
}

func (k *Client) notification(message message) {
	if message.Method == "window/showMessage" {
		var params struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(message.Params, &params) == nil && params.Type == 1 {
			detail := params.Message
			if len(detail) > 4096 {
				detail = detail[:4096]
			}
			k.mu.Lock()
			// This remains a private cause. The supervisor wraps it in the
			// fixed workspace_load_failed public contract before delivery.
			k.initialErr = fmt.Errorf("backend rejected keeper configuration or workspace: %s", detail)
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
		return
	}
	key := string(params.Token)
	k.mu.Lock()
	_, existing := k.progress[key]
	if params.Value.Kind == "begin" && (existing || len(k.progress) < 1024) && validToken(params.Token) {
		k.progress[key] = params.Value.Title
	}
	title := k.progress[key]
	if params.Value.Kind == "end" {
		delete(k.progress, key)
	}
	if params.Value.Kind == "end" && title == initialTitle {
		k.initialOnce.Do(func() {
			k.initialResult = k.initialErr
			close(k.initialDone)
		})
	}
	k.mu.Unlock()
}

// ErrInitialLoadInterrupted reports that the backend connection ended before
// its initial workspace load finished. The load produced no result, so the
// error describes the backend, not the workspace.
var ErrInitialLoadInterrupted = errors.New("initial workspace load interrupted")

// AwaitInitialLoad observes completion, not semantic success. A supervisor must
// additionally validate the effective workspace before publishing freshness.
func (k *Client) AwaitInitialLoad(ctx context.Context) error {
	select {
	case <-k.initialDone:
		return k.completedInitialLoad()
	case <-k.done:
		// A load that completed before the connection ended keeps its result.
		select {
		case <-k.initialDone:
			return k.completedInitialLoad()
		default:
		}
		return fmt.Errorf("%w: %w", ErrInitialLoadInterrupted, k.readerError())
	case <-ctx.Done():
		return fmt.Errorf("initial workspace load attempt did not complete: %w", ctx.Err())
	}
}

func (k *Client) completedInitialLoad() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.initialResult
}

func (k *Client) readerError() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readErr == nil {
		return io.ErrClosedPipe
	}
	return k.readErr
}

func closeConnection(conn net.Conn) error {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func (k *Client) stopTransport() error {
	k.cancel()
	closeErr := closeConnection(k.conn)
	select {
	case <-k.done:
		return closeErr
	case <-time.After(joinTimeout):
		return errors.Join(closeErr, errors.New("keeper reader did not terminate after transport close"))
	}
}

func (k *Client) retireHandle() {
	k.mu.Lock()
	adapter, handle := k.adapter, k.handle
	k.mu.Unlock()
	if adapter != nil {
		adapter.RetireSession(handle)
	}
}

func (k *Client) Close(ctx context.Context) error {
	k.closeMu.Lock()
	defer k.closeMu.Unlock()
	if k.closed {
		return k.closeErr
	}
	k.closed = true
	k.retireHandle()
	select {
	case <-k.done:
		k.closeErr = k.readerError()
		return k.closeErr
	default:
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	shutdownErr := k.call(shutdownCtx, "shutdown", nil, nil)
	var exitErr error
	if shutdownErr == nil {
		// Sending exit after a failed shutdown can terminate the shared backend.
		exitErr = k.notify(shutdownCtx, "exit", nil)
	}
	k.closeErr = errors.Join(shutdownErr, exitErr, k.stopTransport())
	return k.closeErr
}
