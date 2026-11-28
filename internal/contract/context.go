package contract

import (
	"encoding/json"
	"sync"
	"time"
)

// State distinguishes semantic usability from process and protocol startup.
type State string

const (
	StateInactive     State = "inactive"
	StateStarting     State = "starting"
	StateInitializing State = "initializing"
	StateLoading      State = "loading"
	StateReady        State = "ready"
	StateDegraded     State = "degraded"
	StateRetiring     State = "retiring"
	StateFailed       State = "failed"
)

// Selection is the result of an external workspace resolver. This package does
// not infer workspace identity from filenames or probe the filesystem.
type Selection struct {
	Automatic bool
	Root      RootKind
}

// RootKind distinguishes a valid non-Go directory from an unavailable root.
type RootKind string

const (
	RootGo          RootKind = "go"
	RootNonGo       RootKind = "non_go"
	RootUnavailable RootKind = "unavailable"
)

// Limits bounds retained requests and their whole-pipeline lifetime.
type Limits struct {
	MaxPending     int
	RequestTimeout time.Duration
}

// Readiness contains independent broker-confirmed facts. WorkspaceLoaded and
// Fresh must not be inferred solely from native progress or empty diagnostics.
type Readiness struct {
	ProcessStarted  bool `json:"processStarted"`
	EndpointReady   bool `json:"endpointReady"`
	SessionReady    bool `json:"sessionReady"`
	WorkspaceLoaded bool `json:"workspaceLoaded"`
	Fresh           bool `json:"fresh"`
}

// Status is a stable status shape. Reason and error codes are machine-readable.
type Status struct {
	Identity  Identity  `json:"identity"`
	State     State     `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	Readiness Readiness `json:"readiness"`
	Pending   int       `json:"pending"`
	Failure   *Failure  `json:"error,omitempty"`
}

// Event describes evidence supplied by an adapter, not an upstream RPC method.
type Event string

const (
	EventProcessStarted       Event = "process_started"
	EventEndpointReady        Event = "endpoint_ready"
	EventSessionReady         Event = "session_ready"
	EventWorkspaceLoaded      Event = "workspace_loaded"
	EventFresh                Event = "fresh"
	EventDirty                Event = "dirty"
	EventLoadFailed           Event = "load_failed"
	EventSessionFailed        Event = "session_failed"
	EventConfigurationInvalid Event = "configuration_invalid"
	EventBackendDisconnected  Event = "backend_disconnected"
	EventRetire               Event = "retire"
	EventStopped              Event = "stopped"
)

// Coordinator is a concurrency-safe reference policy boundary for one context.
// Adapters own all processes, protocol I/O, validation evidence, and cleanup.
type Coordinator struct {
	mu             sync.Mutex
	identity       Identity
	state          State
	reason         string
	facts          Readiness
	failure        *Error
	limits         Limits
	pending        map[*Request]struct{}
	lastGeneration uint64
}

// New creates an inactive non-Go automatic selection or a starting Go context.
// No constructor path launches a backend. An explicit invalid selection fails.
func New(identity Identity, selection Selection, limits Limits) (*Coordinator, error) {
	if limits.MaxPending <= 0 || limits.RequestTimeout <= 0 {
		return nil, NewError(CodeInvalidConfiguration, identity, nil)
	}
	c := &Coordinator{identity: identity, limits: limits, pending: make(map[*Request]struct{})}
	if err := c.selectRoot(selection); err != nil {
		return nil, err
	}
	c.lastGeneration = c.identity.Generation
	return c, nil
}

func (c *Coordinator) selectRoot(selection Selection) error {
	if selection.Automatic && selection.Root == RootNonGo {
		c.state, c.reason = StateInactive, "non_go_workspace"
		c.identity = Identity{}
		return nil
	}
	if selection.Root == RootUnavailable || selection.Root == RootNonGo {
		return NewError(CodeUnavailableRoot, c.identity, nil)
	}
	if selection.Root != RootGo || !c.identity.valid() {
		return NewError(CodeInvalidConfiguration, c.identity, nil)
	}
	c.state, c.reason = StateStarting, "awaiting_process"
	return nil
}

// Status returns a detached snapshot; callers cannot mutate coordinator state.
func (c *Coordinator) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := Status{Identity: c.identity, State: c.state, Reason: c.reason, Readiness: c.facts, Pending: len(c.pending)}
	if c.failure != nil {
		data := c.failure.Data()
		status.Failure = &data
	}
	return status
}

// Apply accepts a legal transition from the event's captured identity. Adapters
// must retain that identity when work starts, not read the latest identity when
// a callback arrives. Rejected events leave state unchanged. cause stays private.
func (c *Coordinator) Apply(identity Identity, event Event, cause error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if identity != c.identity {
		return NewError(CodeStaleGeneration, identity, nil)
	}
	switch {
	case event == EventProcessStarted && c.state == StateStarting && !c.facts.ProcessStarted:
		c.facts.ProcessStarted = true
		c.reason = "awaiting_endpoint"
	case event == EventEndpointReady && c.state == StateStarting && c.facts.ProcessStarted:
		c.facts.EndpointReady = true
		c.state, c.reason = StateInitializing, "awaiting_session"
	case event == EventSessionReady && c.state == StateInitializing:
		c.facts.SessionReady = true
		c.state, c.reason = StateLoading, "awaiting_workspace_validation"
	case event == EventWorkspaceLoaded && c.state == StateLoading && !c.facts.WorkspaceLoaded:
		c.facts.WorkspaceLoaded = true
		c.reason = "awaiting_freshness"
	case event == EventFresh && c.facts.WorkspaceLoaded && (c.state == StateLoading || c.state == StateDegraded):
		c.facts.Fresh = true
		c.state, c.reason = StateReady, ""
	case event == EventDirty && c.state == StateReady:
		c.facts.Fresh = false
		c.state, c.reason = StateDegraded, "refresh_required"
	case event == EventLoadFailed && c.state == StateLoading:
		c.failLocked(CodeWorkspaceLoadFailed, cause)
	case event == EventSessionFailed && c.state == StateInitializing:
		c.failLocked(CodeBackendFailure, cause)
	case event == EventConfigurationInvalid && c.active():
		c.failLocked(CodeInvalidConfiguration, cause)
	case event == EventBackendDisconnected && c.active():
		c.failLocked(CodeBackendFailure, cause)
	case event == EventRetire && c.state != StateInactive && c.state != StateRetiring:
		c.state, c.reason = StateRetiring, "retiring_generation"
		c.facts.Fresh = false
		c.abortAllLocked(NewError(CodeStaleGeneration, c.identity, nil))
	case event == EventStopped && c.state == StateRetiring:
		c.state, c.reason, c.facts = StateInactive, "stopped", Readiness{}
	default:
		return NewError(CodeInvalidConfiguration, c.identity, nil)
	}
	return nil
}

func (c *Coordinator) active() bool {
	return c.state != StateInactive && c.state != StateFailed && c.state != StateRetiring
}

func (c *Coordinator) failLocked(code Code, cause error) {
	c.state, c.reason = StateFailed, "failed"
	c.facts = Readiness{}
	c.failure = NewError(code, c.identity, cause)
	c.abortAllLocked(c.failure)
}

func (c *Coordinator) abortAllLocked(failure *Error) {
	for request := range c.pending {
		// Expiry takes precedence even if its AfterFunc callback has not yet
		// acquired the coordinator lock.
		if !request.expireLocked() {
			request.finishLocked(failure.at(request.stage))
		}
	}
}

// Restart begins a repaired or deliberately stopped context at a new generation.
// The adapter must already have joined the obsolete backend/session's owned work;
// this method does not perform that cleanup or rebind a live editor.
func (c *Coordinator) Restart(identity Identity, selection Selection) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateFailed && c.state != StateInactive || !identity.valid() || identity.Generation <= c.lastGeneration {
		return NewError(CodeStaleGeneration, identity, nil)
	}
	previous := c.identity
	c.identity = identity
	if err := c.selectRoot(selection); err != nil {
		c.identity = previous
		return err
	}
	c.facts, c.failure = Readiness{}, nil
	c.lastGeneration = identity.Generation
	return nil
}

// MCPInitialization is the inactive handshake result for a protocol version
// already selected by the transport. It makes no native-tool compatibility claim.
type MCPInitialization struct {
	ProtocolVersion string            `json:"protocolVersion"`
	Capabilities    MCPCapabilities   `json:"capabilities"`
	ServerInfo      MCPServerInfo     `json:"serverInfo"`
	Instructions    string            `json:"instructions"`
	Meta            map[string]Status `json:"_meta"`
}

// MCPCapabilities declares a tools/list endpoint without claiming listChanged.
type MCPCapabilities struct {
	Tools struct{} `json:"tools"`
}

// MCPServerInfo identifies the broker, not an unstarted gopls process.
type MCPServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// MCPToolsList holds unmodified native tool descriptors, or an explicit empty
// array for inactive startup. This package does not populate an active catalog.
type MCPToolsList struct {
	Tools []json.RawMessage `json:"tools"`
}

// InactiveMCP permits the outer transport to complete initialization normally
// outside Go. The constructor and this method perform no backend operations.
func (c *Coordinator) InactiveMCP(protocolVersion, serverVersion string) (MCPInitialization, MCPToolsList, error) {
	status := c.Status()
	if status.State != StateInactive || status.Reason != "non_go_workspace" {
		return MCPInitialization{}, MCPToolsList{}, NewError(CodeNotReady, status.Identity, nil)
	}
	return MCPInitialization{
		ProtocolVersion: protocolVersion,
		ServerInfo:      MCPServerInfo{Name: "goplsd", Version: serverVersion},
		Instructions:    "Inactive: no Go workspace was selected. No backend is running and no tools are available. Select a Go root through the controlled rebind workflow.",
		Meta:            map[string]Status{"go-extras.github.io/goplsd/status": status},
	}, MCPToolsList{Tools: []json.RawMessage{}}, nil
}
