package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/shortgo"
)

const MetadataKey = "go-extras.github.io/goplsd/context"
const MinimumSequenceKey = "go-extras.github.io/goplsd/minSequence"

// The engine gives short answers to a call with this key: relative paths, one
// line for each result, and no declarations of the standard library.
const briefKey = "go-extras.github.io/gopls/brief"

// The engine answers a question for errors before this Unix time in
// milliseconds, even if it has not checked all packages. Its answer says so in
// a line that begins with incompleteErrors.
const (
	deadlineKey      = "go-extras.github.io/gopls/deadline"
	incompleteErrors = "INCOMPLETE: "
	maxErrorReserve  = 5 * time.Second // to write the errors and to deliver them
)

// Selection is immutable launcher intent. Client roots are consulted only when
// no explicit root/context was selected. CWD is captured by the launcher once.
type Selection struct {
	EditorSession string   `json:"editorSession,omitempty"`
	ContextID     string   `json:"contextId,omitempty"`
	Root          string   `json:"root,omitempty"`
	Profile       string   `json:"profile,omitempty"`
	CWD           string   `json:"cwd"`
	Multi         bool     `json:"multi,omitempty"`
	Resilient     bool     `json:"resilient,omitempty"`
	Indexed       bool     `json:"indexed,omitempty"`
	Hybrid        bool     `json:"hybrid,omitempty"`
	Roots         []string `json:"-"`
}

// Hybrid connections also carry go_* tools. Only the broker's own tools can
// use the shared index. Direct calls bypass the wait, and a native fallback
// still checks its own binding in the service.
func (s Selection) enrollCall(request mcp.Request) bool {
	if !s.Hybrid {
		return s.Indexed
	}
	params, ok := request.GetParams().(*mcp.CallToolParamsRaw)
	return ok && params != nil && strings.HasPrefix(params.Name, "goplsd_")
}

type Binding interface {
	InitializeResult(context.Context) (*mcp.InitializeResult, manager.Metadata, error)
	ListTools(context.Context, *mcp.ListToolsParams, uint64) (*mcp.ListToolsResult, manager.Metadata, error)
	CallTool(context.Context, *mcp.CallToolParams, uint64) (*mcp.CallToolResult, manager.Metadata, error)
	Release() error
	PinDelivery(context.Context, manager.Metadata) (context.Context, func(), error)
}

// scopedToolBinding can transfer a request-owned binding to the wire delivery
// pin. A successful borrowed result retains its keeper until the write joins.
type scopedToolBinding interface {
	CallScopedTool(context.Context, *mcp.CallToolParams, uint64) (*mcp.CallToolResult, manager.Metadata, Binding, error)
}

// catalogBinding lists its tools without a look at the files of the project,
// which do not change them.
type catalogBinding interface {
	Catalog(context.Context) ([]*mcp.Tool, manager.Metadata, error)
}

type Choice struct {
	ContextID string `json:"contextId"`
	ProjectID string `json:"projectId"`
	Root      string `json:"root"`
	Profile   string `json:"profile"`
	// Default marks the profile that the project uses without a selection.
	Default bool `json:"-"`
	// Failure says why the profile does not work. Only a lookup of one path
	// returns such choices, and they have no context.
	Failure error `json:"-"`
}

// SelectionError includes explicit choices without choosing an arbitrary root.
type SelectionError struct {
	Failure   *contract.Error
	Available []Choice
}

func (e *SelectionError) Error() string { return e.Failure.Error() }
func (e *SelectionError) Unwrap() error { return e.Failure }

type Router interface {
	Attach(context.Context, Selection, string) (Binding, error)
	AttachInitialization(context.Context, Selection, string) (Binding, error)
	// Choices lists all contexts, or only those of the project with a path.
	// If a profile of that project works, those that fail are in the list, too.
	Choices(ctx context.Context, path string) ([]Choice, error)
}

// Observer receives only generated IDs, fixed operation names and safe codes.
type Observer interface {
	Request(string, string, string, manager.Metadata, time.Duration, error)
}

type connection struct {
	router    Router
	selection Selection
	clientID  string
	observer  Observer
	lifetime  context.Context
	mu        sync.Mutex
	binding   Binding
	err       error
	ready     chan struct{}
	readyOnce sync.Once
	deferred  bool
	changed   bool
	enrolls   bool // The launcher runs with --auto-project.
	wire      *Transport

	initializationTimeout time.Duration

	// A resilient connection answers first and loads its project in the
	// background. All of this except the channels is guarded by mu.
	workspace   workspaceAttachment
	target      Selection     // selection plus the launcher's answer
	lookup      <-chan Lookup // nil once the launcher has answered
	located     chan struct{} // closed when target is known
	loading     chan struct{} // closed when the running load ends
	loadStarted time.Time
	loadBegan   time.Time // earlier than loadStarted if the connection has joined a load
	loadEnded   time.Time
	native      []*mcp.Tool // tools of the attached project
	listed      []*mcp.Tool // the catalog that the client has

	// Report the first temporary lease cleanup timeout on shutdown.
	releaseErr error // of a lease that ended in the background

	// These have an entry for each running part of a query. Those that can come
	// from the source files must not wait behind the others during a load.
	parts, sourceParts chan struct{}

	// The gaps that this client was told about in full, by context.
	explained map[string]*contract.Incomplete

	// Other projects that a call named by a path, and what is known about
	// the project of a directory with a module or a checkout.
	visits map[visitKey]*visit
	places map[string]visitKey
	// profile is the default profile of the connection's own project if the
	// session did not select one. A lookup of another project sets it.
	profile string
	ending  sync.WaitGroup
}

// Run serves exactly one downstream MCP connection. The pinned backend exposes
// tools only and does not request client sampling/elicitation. Those capabilities
// are deliberately not advertised upstream; unexpected requests fail explicitly.
func Run(ctx context.Context, wire *Transport, router Router, selection Selection, observer Observer) error {
	return RunWithLimits(ctx, wire, router, selection, observer, 30*time.Second, 2*time.Minute)
}

// RunWithLimits applies the same absolute deadline to queued routing, loading,
// reconciliation and native execution. The arrival stamp is transport-owned.
func RunWithLimits(ctx context.Context, wire *Transport, router Router, selection Selection, observer Observer, requestTimeout, initializationTimeout time.Duration) error {
	return RunWithLookup(ctx, wire, router, selection, nil, observer, requestTimeout, initializationTimeout)
}

// RunWithLookup serves a resilient connection whose launcher is still looking
// for the project. The answers arrive on lookup. A nil channel means that the
// selection is final.
func RunWithLookup(ctx context.Context, wire *Transport, router Router, selection Selection, lookup <-chan Lookup, observer Observer, requestTimeout, initializationTimeout time.Duration) (runErr error) {
	if requestTimeout <= 0 || initializationTimeout <= 0 {
		return contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	if selection.Indexed {
		wire.enableCallCohorts(indexedCallCohortWindow)
	} else if selection.Hybrid {
		wire.enableCallCohorts(hybridCallCohortWindow)
	}
	c := &connection{router: router, selection: selection, clientID: opaqueID(), observer: observer, lifetime: lifetime, ready: make(chan struct{}), wire: wire,
		initializationTimeout: initializationTimeout, lookup: lookup, enrolls: lookup != nil, located: make(chan struct{}), parts: make(chan struct{}, parallelParts), sourceParts: make(chan struct{}, parallelParts)}
	defer func() { runErr = errors.Join(runErr, c.release()) }()
	server := mcp.NewServer(&mcp.Implementation{Name: "goplsd", Version: "m2"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{"2025-11-25"},
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: selection.Resilient}},
		Logger:                    slog.New(slog.NewTextHandler(io.Discard, nil)),
		InitializedHandler:        c.initialized,
		RootsListChangedHandler:   c.rootsChanged, //nolint:staticcheck // The qualified backend intentionally uses MCP 2025-11-25, whose roots feature remains supported.
	})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(callCtx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			defer wire.finishNotification(request)
			arrived := time.Now()
			if extra := request.GetExtra(); extra != nil {
				if stamp, err := strconv.ParseInt(extra.Header.Get(receivedHeader), 10, 64); err == nil {
					arrived = time.Unix(0, stamp)
				}
			}
			budget := requestTimeout
			if method == "initialize" || method == "notifications/initialized" {
				budget = initializationTimeout
			}
			callCtx, stop := context.WithDeadline(callCtx, arrived.Add(budget))
			defer stop()
			stopLifetime := context.AfterFunc(lifetime, stop)
			defer stopLifetime()
			if method == "tools/call" && selection.enrollCall(request) {
				var err error
				if callCtx, err = wire.waitCallCohort(callCtx, request); err != nil {
					return nil, rpcError(err)
				}
			}
			switch method {
			case "initialize":
				return c.initialize(callCtx, next, request)
			case "tools/list", "tools/call":
				return c.tools(callCtx, method, request)
			default:
				return next(callCtx, method, request)
			}
		}
	})
	stop := context.AfterFunc(lifetime, func() {
		if err := wire.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			c.setFailure(err)
		}
	})
	defer stop()
	session, err := server.Connect(lifetime, wire, nil)
	if err != nil {
		return err
	}
	err = session.Wait()
	cancel()
	if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (c *connection) initialize(ctx context.Context, next mcp.MethodHandler, request mcp.Request) (mcp.Result, error) {
	if c.selection.Resilient && (!c.selection.Multi || c.selection.EditorSession != "") || c.lookup != nil && (!c.selection.Resilient || c.selection.selected()) {
		return nil, rpcError(contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil))
	}
	if (c.selection.Indexed || c.selection.Hybrid) && (c.selection.Multi || c.selection.EditorSession != "") || c.selection.Indexed && c.selection.Hybrid {
		return nil, rpcError(contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil))
	}
	result, err := next(ctx, "initialize", request)
	if err != nil {
		return result, err
	}
	params, ok := request.GetParams().(*mcp.InitializeParams)
	if !ok {
		return nil, rpcError(contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil))
	}
	initialized, ok := result.(*mcp.InitializeResult)
	if !ok {
		return nil, rpcError(contract.NewError(contract.CodeBackendFailure, contract.Identity{}, nil))
	}
	if c.selection.Resilient {
		c.startResilient()
		initialized.Instructions = resilientInstructions
		c.readyOnce.Do(func() { close(c.ready) })
		return initialized, nil
	}
	if c.selection.Multi && c.selection.Root == "" && c.selection.ContextID == "" && c.selection.EditorSession == "" {
		c.readyOnce.Do(func() { close(c.ready) })
		return initialized, nil
	}
	if c.selection.ContextID == "" && c.selection.Root == "" && c.selection.EditorSession == "" && params.Capabilities != nil && params.Capabilities.RootsV2 != nil { //nolint:staticcheck // Roots capability presence is required by the pinned MCP 2025-11-25 routing contract.
		// MCP allows roots/list only after initialized. The qualified v0.24.0
		// endpoint omits Instructions, so deferring attachment loses no text.
		c.mu.Lock()
		c.deferred = true
		c.mu.Unlock()
		return initialized, nil
	}
	if err := c.attach(ctx, c.selection); err != nil {
		if c.selection.Indexed || c.selection.Hybrid {
			err = indexedInitializationError(err)
		}
		return nil, rpcError(err)
	}
	c.mu.Lock()
	binding := c.binding
	c.mu.Unlock()
	if binding == nil {
		return initialized, nil
	}
	native, _, err := binding.InitializeResult(ctx)
	if err != nil {
		return nil, rpcError(err)
	}
	initialized.Instructions = native.Instructions
	return initialized, nil
}

func indexedInitializationError(err error) error {
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		data := failure.Data()
		if data.Code == contract.CodeTimeout {
			return contract.NewInitializationTimeout(data.Identity, err)
		}
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.NewInitializationTimeout(contract.Identity{}, err)
	}
	return err
}

func (c *connection) attach(ctx context.Context, selection Selection) error {
	binding, err := c.router.AttachInitialization(ctx, selection, c.clientID)
	c.mu.Lock()
	if c.changed {
		c.mu.Unlock()
		stale := contract.NewError(contract.CodeStaleGeneration, contract.Identity{}, nil)
		if binding != nil {
			return errors.Join(stale, binding.Release())
		}
		return stale
	}
	c.binding, c.err = binding, err
	c.mu.Unlock()
	c.readyOnce.Do(func() { close(c.ready) })
	return err
}

func (c *connection) initialized(ctx context.Context, request *mcp.InitializedRequest) {
	c.mu.Lock()
	deferred := c.deferred
	c.mu.Unlock()
	if !deferred {
		return
	}
	rootsContext, cancelRoots := context.WithTimeout(ctx, 30*time.Second)
	roots, err := request.Session.ListRoots(rootsContext, &mcp.ListRootsParams{}) //nolint:staticcheck // Query roots after initialized as required by the pinned MCP 2025-11-25 lifecycle.
	cancelRoots()
	selection := c.selection
	if err == nil {
		for _, root := range roots.Roots {
			selection.Roots = append(selection.Roots, root.URI)
		}
		err = c.attach(ctx, selection)
	}
	if err != nil {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		c.readyOnce.Do(func() { close(c.ready) })
	}
}

func (c *connection) rootsChanged(_ context.Context, _ *mcp.RootsListChangedRequest) {
	if c.selection.Root != "" || c.selection.ContextID != "" || c.selection.EditorSession != "" {
		return
	}
	if c.selection.Multi {
		return
	}
	c.mu.Lock()
	c.changed = true
	c.err = contract.NewError(contract.CodeStaleGeneration, contract.Identity{}, nil)
	binding := c.binding
	c.binding = nil
	c.mu.Unlock()
	c.readyOnce.Do(func() { close(c.ready) })
	if binding != nil {
		if err := binding.Release(); err != nil {
			c.setFailure(err)
		}
	}
}

func (c *connection) release() error {
	c.mu.Lock()
	c.changed = true
	if loading := c.loading; loading != nil {
		c.mu.Unlock()
		// The load needs mu to end. A process that it started can take
		// longer to exit than the cancellation.
		<-loading
		c.mu.Lock()
	}
	binding := c.binding
	c.binding = nil
	c.mu.Unlock()
	failure := c.releaseVisits()
	if binding != nil {
		failure = errors.Join(failure, binding.Release())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return errors.Join(c.releaseErr, failure)
}

// releaseTemporary only owns this call's lease. An unresponsive tool can
// time out in the embedded client's bounded Close after the handler has
// already returned a timeout. That client is detached even on timeout,
// and the next request gets a new lease. Keep other failures terminal.
func (c *connection) releaseTemporary(b Binding) {
	if err := b.Release(); err != nil {
		c.leaseFailed(err)
	}
}

func (c *connection) leaseFailed(err error) {
	if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeTimeout {
		c.reportAtRelease(err)
		return
	}
	c.setFailure(err)
}

// reportAtRelease keeps the first failure for the end of the connection.
func (c *connection) reportAtRelease(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.releaseErr == nil {
		c.releaseErr = err
	}
}

func (c *connection) setFailure(err error) {
	c.mu.Lock()
	c.err = contract.NewError(contract.CodeBackendFailure, contract.Identity{}, err)
	c.mu.Unlock()
}

func (c *connection) get(ctx context.Context) (Binding, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ready:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.binding, c.err
}

func (c *connection) tools(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
	started := time.Now()
	requestID := opaqueID()
	var meta manager.Metadata
	var result mcp.Result
	var err error
	var temporary Binding
	forget := func() {}
	var leave func() // ends the use of another project
	defer func() {
		if temporary != nil {
			c.releaseTemporary(temporary)
		}
		if leave != nil {
			leave()
		}
	}()
	defer func() {
		if c.observer != nil {
			c.observer.Request(requestID, c.clientID, method, meta, time.Since(started), err)
		}
	}()
	binding, err := c.get(ctx)
	if err != nil {
		return toolFailure(method, err)
	}
	minimum, err := requestMinimumSequence(request)
	if err != nil {
		return nil, rpcError(err)
	}
	if method == "tools/list" {
		params, ok := request.GetParams().(*mcp.ListToolsParams)
		if !ok {
			return nil, rpcError(contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil))
		}
		listed := &mcp.ListToolsResult{Tools: []*mcp.Tool{}}
		if c.selection.Resilient {
			listed.Tools = append(listed.Tools, c.resilientTools(ctx)...)
		} else if binding != nil {
			listed, meta, err = binding.ListTools(ctx, params, minimum)
		}
		if err != nil {
			return nil, rpcError(err)
		}
		if c.selection.Multi && listed.NextCursor == "" {
			listed.Tools = append(listed.Tools, multiTools(c.selection.Resilient)...)
			if _, ok := c.router.(SearchRouter); ok {
				listed.Tools = append(listed.Tools, searchTool())
			}
			if c.selection.Resilient {
				listed.Tools = append(listed.Tools, workspaceStatusTool())
			}
			listed.Tools = annotated(listed.Tools)
		}
		result = listed
	} else {
		params, ok := request.GetParams().(*mcp.CallToolParamsRaw)
		if !ok || params == nil {
			return nil, rpcError(contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil))
		}
		broker := c.selection.Multi && slices.Contains([]string{SearchTool, "goplsd_contexts", "goplsd_dispatch", workspaceStatusToolName}, params.Name)
		short := requestMeta(request)[briefKey] != false
		if c.selection.Resilient && params.Name == queryTool {
			answer, failure := c.query(ctx, request, params, minimum, short)
			if err = failure; err != nil {
				return toolFailure(method, err)
			}
			return answer, nil
		}
		switch {
		case c.selection.Resilient && !broker:
			var answer goAnswer
			if answer, err = c.callGo(ctx, params, minimum, short); err != nil {
				return toolFailure(method, err)
			}
			result, meta, binding = answer.result, answer.meta, answer.binding
			temporary, leave, forget = answer.temporary, answer.leave, answer.forget
		case c.selection.Resilient && params.Name == workspaceStatusToolName:
			result, err = c.workspaceStatus(ctx, params.Arguments)
		case c.selection.Multi && params.Name == SearchTool:
			result, err = c.search(ctx, params.Arguments, minimum)
		case c.selection.Multi && (params.Name == "goplsd_contexts" || params.Name == "goplsd_dispatch"):
			result, meta, temporary, err = c.multi(ctx, params)
		case binding == nil:
			err = &jsonrpc.Error{Code: -32602, Message: "unknown tool in inactive workspace"}
		default:
			call := &mcp.CallToolParams{Name: params.Name, Arguments: params.Arguments, Meta: c.callMeta(ctx, params.Name, params.Meta), InputResponses: params.InputResponses, RequestState: params.RequestState}
			result, meta, temporary, err = callNative(ctx, binding, call, minimum)
		}
		if err != nil {
			return toolFailure(method, err)
		}
		if answer, ok := result.(*mcp.CallToolResult); ok && (broker || !c.selection.Resilient) {
			from, tool := binding, params.Name
			if temporary != nil {
				from = temporary
			}
			if tool == "goplsd_dispatch" {
				tool = dispatchedTool(params)
			}
			if c.selection.Resilient && short {
				answer = shortDeclarations(tool, answer)
				result = answer
			}
			forget = c.noteIncomplete(answer, from, tool, meta.Identity.ContextID)
		}
	}
	if result != nil && meta.Identity.ContextID != "" {
		values := maps.Clone(result.GetMeta())
		if values == nil {
			values = mcp.Meta{}
		}
		values[MetadataKey] = meta
		result.SetMeta(values)
		selected := binding
		if temporary != nil {
			selected = temporary
		}
		deliveryCtx, release, pinErr := c.pinResult(ctx, selected, meta)
		if pinErr != nil {
			forget()
			err = pinErr
			return toolFailure(method, err)
		}
		// The writer needs the lease, so the visit goes on until then.
		leased, left := temporary, leave
		finish := func(sent bool) {
			if !sent {
				forget()
			}
			release()
			if leased != nil {
				c.releaseTemporary(leased)
			}
			if left != nil {
				left()
			}
		}
		if err = c.wire.pin(request, deliveryCtx, finish); err != nil {
			forget()
			release()
			return toolFailure(method, err)
		}
		temporary, leave = nil, nil
	}
	return result, nil
}

func callNative(ctx context.Context, binding Binding, call *mcp.CallToolParams, minimum uint64) (*mcp.CallToolResult, manager.Metadata, Binding, error) {
	if scoped, ok := binding.(scopedToolBinding); ok {
		return scoped.CallScopedTool(ctx, call, minimum)
	}
	result, meta, err := binding.CallTool(ctx, call, minimum)
	return result, meta, nil, err
}

// The transport frees an ID before writing, so a client can refill its
// window as soon as it sees the response. The manager still counts that
// delivery until Write returns. Wait for a slot before pinning the next
// result, without holding the writer lock or blocking cancellation frames.
func (c *connection) pinResult(ctx context.Context, binding Binding, meta manager.Metadata) (context.Context, func(), error) {
	slots := c.wire.deliverySlots
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	// A handler returns before its result is written. Keep the original
	// deadline but let the transport own cancellation during the write.
	delivery := context.WithoutCancel(ctx)
	var stop context.CancelFunc
	if deadline, ok := ctx.Deadline(); ok {
		delivery, stop = context.WithDeadline(delivery, deadline)
	} else {
		delivery, stop = context.WithCancel(delivery)
	}
	pinned, release, err := binding.PinDelivery(delivery, meta)
	if err != nil {
		stop()
		<-slots
		return nil, nil, err
	}
	return pinned, func() {
		release()
		stop()
		<-slots
	}, nil
}

// callMeta asks for short answers on a connection for an agent, which pays for
// every byte, and for the errors that are found in time. All others compare or
// parse the texts of gopls.
func (c *connection) callMeta(ctx context.Context, tool string, meta mcp.Meta) mcp.Meta {
	if !c.selection.Resilient {
		return meta
	}
	meta = maps.Clone(meta)
	if meta == nil {
		meta = mcp.Meta{}
	}
	if _, chosen := meta[briefKey]; !chosen {
		meta[briefKey] = true
	}
	if end, ok := ctx.Deadline(); ok && tool == errorTool {
		at := float64(end.Add(-min(maxErrorReserve, time.Until(end)/5)).UnixMilli())
		if earlier, ok := meta[deadlineKey].(float64); !ok || at < earlier {
			meta[deadlineKey] = at
		}
	}
	return meta
}

// shortDeclarations shortens the answers that consist of declarations. A part
// without code, such as a note of goplsd, stays as it is.
func shortDeclarations(tool string, result *mcp.CallToolResult) *mcp.CallToolResult {
	if result == nil || result.IsError || tool != "go_package_api" && tool != "go_file_context" {
		return result
	}
	texts := make([]mcp.TextContent, len(result.Content))
	parts := make([]string, len(result.Content))
	for i, content := range result.Content {
		text, ok := content.(*mcp.TextContent)
		if !ok {
			return result
		}
		texts[i], parts[i] = *text, text.Text
	}
	short, note := shortgo.Texts(parts)
	if slices.Equal(short, parts) {
		return result
	}
	shortened := *result
	shortened.Content = nil
	for i := range texts {
		if short[i] != parts[i] && note != "" {
			// A partial answer still begins with its own explanation.
			shortened.Content = append(shortened.Content, &mcp.TextContent{Text: note})
			note = ""
		}
		texts[i].Text = short[i]
		shortened.Content = append(shortened.Content, &texts[i])
	}
	return &shortened
}

func requestMeta(request mcp.Request) mcp.Meta {
	switch params := request.GetParams().(type) {
	case *mcp.ListToolsParams:
		if params != nil {
			return params.Meta
		}
	case *mcp.CallToolParamsRaw:
		if params != nil {
			return params.Meta
		}
	}
	return nil
}

func requestMinimumSequence(request mcp.Request) (uint64, error) {
	if extra := request.GetExtra(); extra != nil {
		if value := extra.Header.Get(sequenceHeader); value != "" {
			sequence, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return 0, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
			}
			return sequence, nil
		}
	}
	return minimumSequence(requestMeta(request))
}

func rpcError(err error) error {
	if selection, ok := errors.AsType[*SelectionError](err); ok {
		data, marshalErr := json.Marshal(map[string]any{"failure": selection.Failure.Data(), "choices": selection.Available})
		if marshalErr == nil {
			return &jsonrpc.Error{Code: -32602, Message: selection.Failure.Data().Message, Data: data}
		}
	}
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		wire := failure.LSPError()
		data, marshalErr := json.Marshal(wire.Data)
		if marshalErr != nil {
			return &jsonrpc.Error{Code: -32603, Message: "internal failure"}
		}
		return &jsonrpc.Error{Code: int64(wire.Code), Message: wire.Message, Data: data}
	}
	if native, ok := errors.AsType[*jsonrpc.Error](err); ok {
		return native
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return rpcError(contract.NewError(contract.CodeTimeout, contract.Identity{}, err))
	}
	if errors.Is(err, context.Canceled) {
		return rpcError(contract.NewError(contract.CodeCancelled, contract.Identity{}, err))
	}
	return &jsonrpc.Error{Code: -32603, Message: "backend operation failed"}
}

func toolFailure(method string, err error) (mcp.Result, error) {
	if several, ok := errors.AsType[*severalFunctions](err); ok {
		return problem(several.Error()), nil
	}
	if _, ok := errors.AsType[*contract.Error](err); !ok {
		if errors.Is(err, context.DeadlineExceeded) {
			err = contract.NewError(contract.CodeTimeout, contract.Identity{}, err)
		} else if errors.Is(err, context.Canceled) {
			err = contract.NewError(contract.CodeCancelled, contract.Identity{}, err)
		}
	}
	if failure, ok := errors.AsType[*contract.Error](err); ok && method == "tools/call" && failure.Data().Code != contract.CodeCancelled {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: failure.Data().ToolMessage()}}, Meta: mcp.Meta{contract.ErrorMetadataKey: failure.Data()}}, nil
	}
	return nil, rpcError(err)
}

func opaqueID() string {
	var data [16]byte
	_, _ = rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func multiTools(resilient bool) []*mcp.Tool {
	tools := []*mcp.Tool{
		{Name: "goplsd_contexts", Description: "List the registered Go projects and their worktrees with the context IDs for goplsd_dispatch, without starting backends. Set path to a file or directory to get only the project that contains it, which is faster.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string", "description": "absolute path of a file or directory in the project"}}, "additionalProperties": false}},
		{Name: "goplsd_dispatch", Description: "Call a native gopls tool in an explicitly selected context.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"contextId": map[string]any{"type": "string"}, "tool": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "object"}}, "required": []string{"contextId", "tool"}, "additionalProperties": false}},
	}
	if resilient {
		tools[0].Description = "List the registered Go projects. The go_* tools answer for all of them and for their Git worktrees: pass the absolute path of a file there, or set dir. Set path to get the context ID of one project or worktree."
		tools[1].Description = "Call a go_* tool with a context ID from goplsd_contexts. Only a project with several build profiles needs this. For another project or Git worktree, pass its path to the tool itself."
	}
	return tools
}

func (c *connection) multi(ctx context.Context, params *mcp.CallToolParamsRaw) (mcp.Result, manager.Metadata, Binding, error) {
	if params.Name == "goplsd_contexts" {
		var arguments struct {
			Path string `json:"path"`
		}
		if len(params.Arguments) != 0 {
			if err := json.Unmarshal(params.Arguments, &arguments); err != nil {
				return nil, manager.Metadata{}, nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
			}
		}
		if c.selection.Resilient {
			result, err := c.projectList(ctx, arguments.Path)
			return result, manager.Metadata{}, nil, err
		}
		choices, err := c.router.Choices(ctx, arguments.Path)
		if err != nil {
			return nil, manager.Metadata{}, nil, err
		}
		data, err := json.Marshal(working(choices))
		if err != nil {
			return nil, manager.Metadata{}, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, manager.Metadata{}, nil, nil
	}
	var arguments struct {
		ContextID string          `json:"contextId"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params.Arguments, &arguments); err != nil || arguments.ContextID == "" || arguments.Tool == "" || arguments.Tool == "goplsd_dispatch" || arguments.Tool == "goplsd_contexts" || arguments.Tool == SearchTool || arguments.Tool == workspaceStatusToolName {
		return nil, manager.Metadata{}, nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
	}
	binding, err := c.router.Attach(ctx, Selection{ContextID: arguments.ContextID}, c.clientID)
	if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeUnknownContext {
		err = contract.NewUnknownContextError(err)
	}
	if err != nil {
		return nil, manager.Metadata{}, nil, err
	}
	if binding == nil {
		return nil, manager.Metadata{}, nil, contract.NewUnknownContextError(nil)
	}
	minimum, err := minimumSequence(params.Meta)
	if err != nil {
		return nil, manager.Metadata{}, binding, err
	}
	result, metadata, err := binding.CallTool(ctx, &mcp.CallToolParams{Name: arguments.Tool, Arguments: arguments.Arguments, Meta: c.callMeta(ctx, arguments.Tool, params.Meta)}, minimum)
	return result, metadata, binding, err
}

func minimumSequence(meta mcp.Meta) (uint64, error) {
	value, ok := meta[MinimumSequenceKey]
	if !ok {
		return 0, nil
	}
	if value == nil {
		return 0, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return 0, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
	}
	var sequence uint64
	if err := json.Unmarshal(data, &sequence); err != nil || string(data) == "null" || sequence > 1<<53-1 {
		return 0, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
	}
	return sequence, nil
}
