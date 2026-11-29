// Package backend implements the qualified stock-gopls compatibility boundary.
// Supervisors own processes and endpoint access; keepers own LSP framing and
// callbacks. This package never infers analysis freshness from protocol startup.
package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const startupTimeout = 30 * time.Second

// Bound remembered native IDs, including retired ones. Reusing an upstream ID
// within an epoch is unsupported; a supervisor can start a new epoch at this
// limit without making any old handle current again.
const maxSessionIdentities = 65536

// KeeperConnection is one already connected, caller-owned LSP connection.
// Both methods must honor ctx and bound framing and retained messages. The
// caller implements callbacks and closes/joins the connection on every failed
// initialization or retirement. A separate inspection connection is invalid.
type KeeperConnection interface {
	Call(ctx context.Context, method string, params, result any) error
	Notify(ctx context.Context, method string, params any) error
}

// Handle identifies a native session within one supervisor-assigned backend
// incarnation. Epochs must be nonzero and never reused by that supervisor.
type Handle struct {
	BackendEpoch uint64 `json:"backendEpoch"`
	SessionID    string `json:"sessionId"`
}

// Readiness reports separate protocol facts, never semantic readiness. A
// future freshness controller must establish workspace loading and freshness.
type Readiness struct {
	ProcessStarted  bool `json:"processStarted"`
	LSPInitialized  bool `json:"lspInitialized"`
	MCPInitialized  bool `json:"mcpInitialized"`
	WorkspaceLoaded bool `json:"workspaceLoaded"`
	Fresh           bool `json:"fresh"`
}

type sessionState struct {
	identity           contract.Identity
	ready              Readiness
	ctx                context.Context
	cancel             context.CancelFunc
	startupDeadline    time.Time
	lazyMCP            bool
	everMCPInitialized bool
	mcpConnections     int
}

// Adapter belongs to exactly one owned backend epoch. It does not start or
// authenticate a process. Only that process's stdout/stderr may feed StartupLog.
// The supervisor must call Retire when the process fails, before replacing it.
type Adapter struct {
	executable   *Executable
	epoch        uint64
	discovery    *Discovery
	mu           sync.Mutex
	started      bool
	retired      bool
	sessions     map[string]*sessionState
	usedSessions map[string]struct{}
	credential   string
}

// New creates an adapter for an inspected executable, before process launch.
func New(epoch uint64, executable *Executable) (*Adapter, error) {
	if executable != nil && executable.private {
		return nil, adapterError(context.Background(), "configuration", contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	return newAdapter(epoch, executable)
}

func newAdapter(epoch uint64, executable *Executable) (*Adapter, error) {
	if epoch == 0 || executable == nil {
		return nil, adapterError(context.Background(), "configuration", contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	discovery, err := NewDiscovery(executable.Release())
	if err != nil {
		return nil, err
	}
	return &Adapter{executable: executable, epoch: epoch, discovery: discovery, sessions: make(map[string]*sessionState), usedSessions: make(map[string]struct{})}, nil
}

// StartupLog accepts only output captured from this adapter's owned child.
// A log record supplies discovery provenance, not OS-level authentication.
func (a *Adapter) StartupLog() io.Writer { return a.discovery }

// Discovery exposes bounded discovery and EOF reporting to the process owner.
func (a *Adapter) Discovery() *Discovery { return a.discovery }

// ProcessStarted records the owner's successful process launch observation.
func (a *Adapter) ProcessStarted() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.retired || a.started {
		return adapterError(context.Background(), "process", contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	a.started = true
	return nil
}

// Initialize obtains identity on conn itself, verifies the executable again,
// and completes LSP initialize/initialized. It retains no initialization params.
// The caller must close conn on failure. The same bounded ctx covers discovery,
// handshake, identity verification, initialization, and notification delivery.
func (a *Adapter) Initialize(parent context.Context, identity contract.Identity, conn KeeperConnection, params any) (Handle, error) {
	ctx, cancel := context.WithTimeout(parent, startupTimeout)
	defer cancel()
	handle, err := a.BeginEditor(ctx, identity, conn)
	if err != nil {
		return Handle{}, err
	}
	accepted := false
	defer func() {
		if !accepted {
			a.RetireSession(handle)
		}
	}()
	var response json.RawMessage
	if err := conn.Call(ctx, "initialize", params, &response); err != nil {
		return Handle{}, adapterError(ctx, "lsp_initialize", identity, contract.CodeBackendFailure, err)
	}
	if err := validateInitializeResponse(ctx, response); err != nil {
		return Handle{}, err
	}
	if err := conn.Notify(ctx, "initialized", map[string]any{}); err != nil {
		return Handle{}, adapterError(ctx, "lsp_initialized", identity, contract.CodeBackendFailure, err)
	}
	if err := a.EditorInitialized(ctx, handle, response, false); err != nil {
		return Handle{}, err
	}
	accepted = true
	return handle, nil
}

// BeginEditor obtains and reserves identity on the editor's own uninitialized
// connection. Its owner must call EditorInitialized only after forwarding the
// accepted initialize response and initialized notification, and retire on EOF.
func (a *Adapter) BeginEditor(ctx context.Context, identity contract.Identity, conn KeeperConnection) (Handle, error) {
	if err := a.checkStartup(ctx, identity, conn); err != nil {
		return Handle{}, err
	}
	endpoints, err := a.discovery.Endpoints(ctx)
	if err != nil {
		return Handle{}, adapterError(ctx, "discovery", identity, contract.CodeBackendFailure, err)
	}
	var response json.RawMessage
	if err := conn.Call(ctx, "gopls/handshake", map[string]any{}, &response); err != nil {
		return Handle{}, adapterError(ctx, "handshake", identity, contract.CodeBackendFailure, err)
	}
	var handshake struct {
		SessionID string `json:"sessionID"`
		GoplsPath string `json:"goplsPath"`
		DebugAddr string `json:"debugAddr"`
	}
	if err := json.Unmarshal(response, &handshake); err != nil || !validSessionID(handshake.SessionID) || handshake.GoplsPath == "" || handshake.DebugAddr != endpoints.Debug {
		return Handle{}, adapterError(ctx, "handshake", identity, contract.CodeUnsupportedBackend, err)
	}
	if err := a.executable.Verify(ctx, handshake.GoplsPath); err != nil {
		return Handle{}, adapterError(ctx, "executable", identity, contract.CodeUnsupportedBackend, err)
	}
	// Reserve identity before initialization, so a duplicate response cannot
	// accidentally replace another connection's live session state.
	handle := Handle{BackendEpoch: a.epoch, SessionID: handshake.SessionID}
	_, err = a.reserve(ctx, identity, handle)
	if err != nil {
		return Handle{}, err
	}
	return handle, nil
}

// EditorInitialized records the native initialize result without inventing client
// capabilities or initialization options. Lazy MCP is used only for editors:
// they may run for hours before their first explicitly attached agent arrives.
func (a *Adapter) EditorInitialized(ctx context.Context, handle Handle, response json.RawMessage, lazyMCP bool) error {
	if err := validateInitializeResponse(ctx, response); err != nil {
		return err
	}
	endpoints, err := a.discovery.Endpoints(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	if err := a.checkLocked(ctx, handle); err != nil {
		a.mu.Unlock()
		return err
	}
	state := a.sessions[handle.SessionID]
	if state.ready.LSPInitialized {
		a.mu.Unlock()
		return adapterError(ctx, "lsp_initialize", state.identity, contract.CodeConflict, nil)
	}
	state.lazyMCP = lazyMCP
	a.mu.Unlock()
	return a.publishLSP(ctx, handle, state, endpoints)
}

func validateInitializeResponse(ctx context.Context, response json.RawMessage) error {
	var initialized struct {
		Capabilities json.RawMessage `json:"capabilities"`
		ServerInfo   *struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(response, &initialized); err != nil || !jsonObject(initialized.Capabilities) || initialized.ServerInfo == nil || initialized.ServerInfo.Name != "gopls" {
		return adapterError(ctx, "lsp_initialize", contract.Identity{}, contract.CodeUnsupportedBackend, err)
	}
	return nil
}

// publishLSP uses the same lock order as MCP publication so listener conflicts
// processed before acceptance cannot produce a ready keeper handle.
func (a *Adapter) publishLSP(ctx context.Context, handle Handle, state *sessionState, endpoints Endpoints) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.discovery.mu.Lock()
	defer a.discovery.mu.Unlock()
	if err := a.checkLocked(ctx, handle); err != nil {
		return adapterError(ctx, "lsp_initialized", state.identity, contract.CodeStaleGeneration, err)
	}
	current, complete, err := a.discovery.snapshotLocked()
	if err != nil || !complete || current != endpoints {
		return adapterError(ctx, "discovery", state.identity, contract.CodeUnsupportedBackend, err)
	}
	state.ready.LSPInitialized = true
	return nil
}

func validSessionID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == id
}

func jsonObject(data []byte) bool {
	var value map[string]json.RawMessage
	return json.Unmarshal(data, &value) == nil && value != nil
}

func (a *Adapter) checkStartup(ctx context.Context, identity contract.Identity, conn KeeperConnection) error {
	if ctx.Err() != nil {
		return adapterError(ctx, "handshake", identity, contract.CodeBackendFailure, nil)
	}
	if conn == nil || identity.BackendEpoch != a.epoch {
		return adapterError(ctx, "handshake", identity, contract.CodeInvalidConfiguration, nil)
	}
	// Reuse S33's identity validation instead of adding another opaque-ID rule.
	if _, err := contract.New(identity, contract.Selection{Root: contract.RootGo}, contract.Limits{MaxPending: 1, RequestTimeout: startupTimeout}); err != nil {
		return adapterError(ctx, "handshake", identity, contract.CodeInvalidConfiguration, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.retired {
		return adapterError(ctx, "handshake", identity, contract.CodeStaleGeneration, nil)
	}
	if !a.started {
		return adapterError(ctx, "process", identity, contract.CodeNotReady, nil)
	}
	return nil
}

func (a *Adapter) reserve(ctx context.Context, identity contract.Identity, handle Handle) (*sessionState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || a.retired {
		return nil, adapterError(ctx, "handshake", identity, contract.CodeStaleGeneration, nil)
	}
	if _, exists := a.usedSessions[handle.SessionID]; exists {
		return nil, adapterError(ctx, "handshake", identity, contract.CodeUnsupportedBackend, nil)
	}
	if len(a.usedSessions) >= maxSessionIdentities {
		return nil, adapterError(ctx, "handshake", identity, contract.CodeResourceExhausted, nil)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	deadline, _ := ctx.Deadline()
	state := &sessionState{identity: identity, ready: Readiness{ProcessStarted: true}, ctx: lifetime, cancel: cancel, startupDeadline: deadline}
	a.sessions[handle.SessionID] = state
	a.usedSessions[handle.SessionID] = struct{}{}
	return state, nil
}

// Check rejects retired, foreign, or unknown handles before routing.
func (a *Adapter) Check(ctx context.Context, handle Handle) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkLocked(ctx, handle)
}

// Endpoint derives the qualified native route from this epoch's own log stream
// and the keeper's current handle. It is discovery, not MCP readiness evidence.
func (a *Adapter) Endpoint(ctx context.Context, handle Handle) (string, error) {
	if err := a.Check(ctx, handle); err != nil {
		return "", err
	}
	endpoints, ready, err := a.discovery.Snapshot()
	if err != nil {
		return "", adapterError(ctx, "discovery", contract.Identity{}, contract.CodeBackendFailure, err)
	}
	if !ready {
		return "", adapterError(ctx, "discovery", contract.Identity{}, contract.CodeNotReady, nil)
	}
	if err := a.Check(ctx, handle); err != nil {
		return "", err
	}
	return endpoints.MCP + "/sessions/" + url.PathEscape(handle.SessionID), nil
}

func (a *Adapter) checkLocked(ctx context.Context, handle Handle) error {
	state := a.sessions[handle.SessionID]
	identity := contract.Identity{}
	if state != nil && handle.BackendEpoch == a.epoch {
		identity = state.identity
	}
	if ctx.Err() != nil || a.retired || handle.BackendEpoch != a.epoch || state == nil {
		return adapterError(ctx, "session", identity, contract.CodeStaleGeneration, nil)
	}
	return nil
}

// Status returns a detached protocol-readiness snapshot for a current handle.
func (a *Adapter) Status(handle Handle) (Readiness, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkLocked(context.Background(), handle); err != nil {
		return Readiness{}, err
	}
	return a.sessions[handle.SessionID].ready, nil
}

// RetireSession invalidates a keeper handle and cancels its MCP connections.
// Its owner must still close/join all transports. This does not send LSP shutdown.
func (a *Adapter) RetireSession(handle Handle) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if handle.BackendEpoch != a.epoch {
		return
	}
	if state := a.sessions[handle.SessionID]; state != nil {
		state.cancel()
		delete(a.sessions, handle.SessionID)
	}
}

// Retire permanently invalidates this backend epoch and cancels its MCP I/O.
// The supervisor joins owned transports/processes before launching a new epoch.
func (a *Adapter) Retire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retired = true
	for id, state := range a.sessions {
		state.cancel()
		delete(a.sessions, id)
	}
}

// Error adds a fixed operation label to the S33 error taxonomy. Backend payloads
// and paths remain only in the private cause, never in Error or JSON output.
type Error struct {
	operation string
	failure   *contract.Error
}

func (e *Error) Error() string { return e.operation + ": " + e.failure.Error() }

// Operation identifies the failed adapter operation using a fixed label.
func (e *Error) Operation() string { return e.operation }

// Data returns a detached copy of the S33 failure.
func (e *Error) Data() contract.Failure { return e.failure.Data() }

func (e *Error) Unwrap() error { return e.failure }

func (e *Error) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Operation string           `json:"operation"`
		Failure   contract.Failure `json:"failure"`
	}{e.operation, e.Data()})
}

func adapterError(ctx context.Context, operation string, identity contract.Identity, code contract.Code, cause error) error {
	if err := ctx.Err(); err != nil {
		cause = err
	}
	if known, ok := errors.AsType[*contract.Error](cause); ok {
		code = known.Data().Code
	}
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		code = contract.CodeTimeout
	case errors.Is(cause, context.Canceled):
		code = contract.CodeCancelled
	}
	stage := contract.StageInitializing
	switch operation {
	case "mcp_request", "mcp_transport":
		stage = contract.StageBackend
	case "mcp_close", "session":
		stage = ""
	}
	return &Error{operation: operation, failure: contract.NewError(code, identity, cause).AtStage(stage)}
}
