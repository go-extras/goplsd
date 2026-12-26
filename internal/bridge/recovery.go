package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
)

const workspaceStatusToolName = "goplsd_workspace_status"

const (
	stateInactive = "inactive"
	stateLoading  = "loading"
	stateAttached = "attached"
	stateDegraded = "degraded"

	stageLocating  = "finding the project"
	stagePreparing = "preparing dependencies"
	stageAnalyzing = "analyzing the project"
)

const (
	// A Go tool call waits this long for the first load. Common clients give
	// a call 60 seconds or more, and the service itself 30.
	loadWait = 20 * time.Second
	// tools/list waits this long to learn whether there is a project at all.
	// Claude Code gives the request 5 seconds.
	locateWait = 2 * time.Second
	// A load that ran out of time continues from what it has cached.
	maxLoadAttempts = 5
	// A call repeats a failed load, but not more often than this.
	retryInterval = 10 * time.Second
	retryAfter    = 5 * time.Second
)

// resilientInstructions is all that many agents see of goplsd before their
// first call, because the clients list the tools only by name. Claude Code cuts
// the text after 2 KB, and sessions without Go code pay for it, too. Codex
// shows only 250 characters of the first line and no names of the tools.
const resilientInstructions = "For Go code, use " + queryTool + " instead of grep, rg, sed or cat. One call reads functions by name or line, lists files and packages, " +
	"and finds all uses and callers. After an edit, go_diagnostics shows the errors.\n" +
	"These tools know types, scopes, interfaces and build tags:\n" +
	"- " + queryTool + ": what does a function do, what is at cli.go:133, what does a file, a package or a dependency declare, " +
	"what uses or calls a symbol, also through interfaces? Put all that you want to know next into one call:\n" + queryExample + "\n" +
	"- go_diagnostics: does the code compile after an edit? It needs no build.\n" +
	"- go_call_hierarchy: how does main reach a function?\n" +
	"go_symbol_source, go_symbol_references, go_search and go_package_api answer one of the questions with more options.\n" +
	"For another project or a Git worktree, pass the absolute path of a file there, or set dir. " +
	"goplsd_contexts lists the projects.\n" +
	"goplsd loads the project in the background. If a call answers that it is still loading, repeat the call. " +
	"An answer that begins with PARTIAL ANSWER comes from the source files only; repeat the call later if you need the complete one. " +
	workspaceStatusToolName + " shows the progress and the reason of a failed load."

// Lookup is the launcher's answer to a connection that started before its
// project was known. Only the local launcher resolves and registers projects.
// The connection treats the root like an explicit one.
type Lookup struct {
	Root    string
	Profile string
	// Preparing announces a root whose dependencies are not ready yet.
	// Another answer follows.
	Preparing bool
	// Failed says that the launcher could not select a project.
	Failed bool
}

// workspaceAttachment is protected by connection.mu. This is the outcome of
// the last attachment, not a claim that the current generation is fresh.
type workspaceAttachment struct {
	State         string            `json:"state"`
	Root          string            `json:"root,omitempty"`
	Stage         string            `json:"stage,omitempty"`
	ContextID     string            `json:"contextId,omitempty"`
	Attempt       int               `json:"attempt,omitempty"`
	ElapsedMillis int64             `json:"elapsedMillis,omitempty"`
	Failure       *contract.Failure `json:"failure,omitempty"`
	NextStep      string            `json:"nextStep,omitempty"`
	// Incomplete is set if some packages of an attached project did not load.
	Incomplete *contract.Incomplete `json:"incomplete,omitempty"`
}

func workspaceStatusTool() *mcp.Tool {
	return &mcp.Tool{
		Name:        workspaceStatusToolName,
		Description: "Show whether the selected Go workspace is loading, attached or failed, and why. After correcting the reported problem, set retry to true to load the same selection again. Other projects remain available by the path of a file there.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"retry": map[string]any{"type": "boolean"}}, "additionalProperties": false},
	}
}

// startResilient runs after the client has its answer to initialize. No later
// step of the selection or the load can fail the connection.
func (c *connection) startResilient() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.target = c.selection
	if c.lookup == nil {
		close(c.located)
		if !c.selection.selected() {
			c.workspace = workspaceAttachment{State: stateInactive}
			return
		}
	}
	c.beginLoadLocked()
}

func (s Selection) selected() bool { return s.Root != "" || s.ContextID != "" }

func (c *connection) beginLoadLocked() {
	if c.changed || c.loading != nil {
		return
	}
	done := make(chan struct{})
	c.loading, c.loadStarted = done, time.Now()
	c.profile = "" // The registration can have changed.
	c.workspace = workspaceAttachment{State: stateLoading, Stage: stageAnalyzing, Attempt: 1}
	if c.lookup != nil {
		c.workspace.Stage = stageLocating
	}
	go c.load(done)
}

// load owns one background attachment until it succeeds or gives up. The
// connection's release cancels and joins it.
func (c *connection) load(done chan struct{}) {
	next, binding, catalog := c.locateAndAttach()
	c.mu.Lock()
	keep := !c.changed && c.lifetime.Err() == nil
	changed := false
	if keep {
		c.workspace, c.binding = next, binding
		c.loadEnded = time.Now()
		if catalog != nil {
			c.native = catalog
		}
		changed = c.catalogChangedLocked()
	}
	c.loading = nil
	c.mu.Unlock()
	if !keep && binding != nil {
		c.releaseTemporary(binding)
	}
	// Waiting calls continue now.
	if changed {
		c.announceCatalog()
	}
	close(done)
}

// catalogChangedLocked reports whether the client has read another catalog.
func (c *connection) catalogChangedLocked() bool {
	return c.listed != nil && !reflect.DeepEqual(c.listed, c.catalogLocked())
}

// announceCatalog asks the client to read the tools again. It uses the
// serialized writer with its five-second frame deadline.
func (c *connection) announceCatalog() {
	if err := c.wire.Write(c.lifetime, &jsonrpc.Request{Method: "notifications/tools/list_changed"}); err != nil && c.lifetime.Err() == nil {
		c.setFailure(err)
	}
}

func (c *connection) locateAndAttach() (workspaceAttachment, Binding, []*mcp.Tool) {
	if c.lookup != nil {
		found, err := c.locate()
		if err != nil {
			failure := contract.NewError(contract.CodeUnavailableRoot, contract.Identity{}, err).Data()
			return workspaceAttachment{State: stateDegraded, Failure: &failure,
				NextStep: "The launcher could not select a Go project. Its message is in the client's log of this server. Reconnect after the repair, or select a project with goplsd_contexts."}, nil, nil
		}
		if !found {
			return workspaceAttachment{State: stateInactive}, nil, nil
		}
	}
	c.mu.Lock()
	target := c.target
	c.mu.Unlock()
	for attempt := 1; ; attempt++ {
		binding, contextID, catalog, err := c.loadWorkspace(target)
		if err == nil {
			return workspaceAttachment{State: stateAttached, ContextID: contextID}, binding, catalog
		}
		failure := safeFailure(err)
		if attempt == maxLoadAttempts || !passing(failure.Code) || c.lifetime.Err() != nil {
			return workspaceAttachment{State: stateDegraded, Failure: &failure, NextStep: contract.Remediation(failure.Code)}, nil, nil
		}
		c.mu.Lock()
		c.workspace.Attempt, c.workspace.Failure = attempt+1, &failure
		c.mu.Unlock()
		if !wait(c.lifetime, time.Duration(attempt)*time.Second) {
			return workspaceAttachment{State: stateDegraded, Failure: &failure}, nil, nil
		}
	}
}

// locate waits for the launcher. A root that still needs its dependencies is
// published at once, because it already tells which tools to list.
func (c *connection) locate() (bool, error) {
	for {
		var answer Lookup
		select {
		case answer = <-c.lookup:
		case <-c.lifetime.Done():
			return false, c.lifetime.Err()
		}
		c.mu.Lock()
		c.target.Root, c.target.Profile = answer.Root, answer.Profile
		c.workspace.Stage = stageAnalyzing
		if answer.Preparing {
			c.workspace.Stage = stagePreparing
		}
		if !answer.Preparing {
			c.lookup = nil
		}
		select {
		case <-c.located:
		default:
			if answer.Root != "" || !answer.Preparing {
				close(c.located)
			}
		}
		changed := answer.Preparing && c.catalogChangedLocked() // The end of the load covers the other case.
		c.mu.Unlock()
		if changed {
			c.announceCatalog()
		}
		if answer.Preparing {
			continue
		}
		if answer.Failed {
			return false, errors.New("project selection failed")
		}
		return answer.Root != "", nil
	}
}

// LoadingRouter tells when a project that still loads has begun to.
type LoadingRouter interface {
	LoadingSince(root string) (since time.Time, loading bool)
}

// loadTime returns how long the project has been loading. The connection can be
// younger: each goplsd query makes a new one, and the load goes on between them.
func (c *connection) loadTime(root string, started time.Time) time.Duration {
	if router, ok := c.router.(LoadingRouter); ok && root != "" {
		if since, loading := router.LoadingSince(root); loading && since.Before(started) {
			started = since
		}
	}
	return time.Since(started)
}

func (c *connection) loadWorkspace(target Selection) (b Binding, contextID string, catalog []*mcp.Tool, err error) {
	ctx, cancel := context.WithTimeout(c.lifetime, c.initializationTimeout)
	defer cancel()
	b, err = c.router.AttachInitialization(ctx, target, c.clientID)
	if err == nil && b == nil {
		err = contract.NewError(contract.CodeNotReady, contract.Identity{}, nil)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		// Asking once keeps tools/list independent of the load of the host.
		// A profile can change the set of tools, but not during a lease.
		catalog, contextID, err = catalogOf(ctx, b)
	}
	if err != nil && b != nil {
		c.releaseTemporary(b)
		b = nil
	}
	return b, contextID, catalog, err
}

// catalogOf returns the tools and the context of a binding.
func catalogOf(ctx context.Context, b Binding) ([]*mcp.Tool, string, error) {
	if b, ok := b.(catalogBinding); ok {
		tools, meta, err := b.Catalog(ctx)
		return tools, meta.Identity.ContextID, err
	}
	listed, _, err := b.ListTools(ctx, &mcp.ListToolsParams{}, 0)
	if err != nil {
		return nil, "", err
	}
	_, meta, err := b.InitializeResult(ctx)
	return listed.Tools, meta.Identity.ContextID, err
}

func safeFailure(err error) contract.Failure {
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		return failure.Data()
	}
	code := contract.CodeBackendFailure
	if errors.Is(err, context.DeadlineExceeded) {
		code = contract.CodeTimeout
	}
	return contract.NewError(code, contract.Identity{}, err).Data()
}

// passing reports whether the same load can succeed without a repair.
func passing(code contract.Code) bool {
	switch code {
	case contract.CodeTimeout, contract.CodeNotReady, contract.CodeOverloaded, contract.CodeStaleGeneration:
		return true
	}
	return false
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// patience leaves a third of the request for the answer itself.
func patience(ctx context.Context) time.Duration {
	limit := loadWait
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end)*2/3)
	}
	return limit
}

// settle waits for the running load, if any. With a partial answer at hand, it
// waits only during the first part of the load, unless the project is loaded
// already and just this connection is slow on a busy machine. After that part it
// also returns if the load cannot end without the user.
func (c *connection) settle(ctx context.Context, partial bool) error {
	c.mu.Lock()
	loading, started := c.loading, c.loadStarted
	c.mu.Unlock()
	if loading == nil {
		return nil
	}
	end := time.Now().Add(patience(ctx))
	finished, err := settled(ctx, loading, min(time.Until(end), time.Until(started.Add(partialWait))))
	if finished || err != nil {
		return err
	}
	if partial {
		c.mu.Lock()
		target := c.target // A look-up can have found it only now.
		c.mu.Unlock()
		if source, ok := c.router.(SourceRouter); !ok || !target.selected() || !source.Loaded(ctx, target) {
			return nil
		}
	}
	if err := c.blockedAccess(ctx); err != nil {
		return err
	}
	_, err = settled(ctx, loading, time.Until(end))
	return err
}

func settled(ctx context.Context, loading <-chan struct{}, limit time.Duration) (bool, error) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-loading:
		return true, nil
	case <-timer.C:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// AccessRouter explains a load that waits for the operating system. A Go
// command that may not read a cache does not fail, it stops in open.
type AccessRouter interface {
	Access(context.Context, Selection) error
}

// blockedAccess returns an error if the service cannot read a directory of the
// selected project. It asks only when a load is slow or ran out of time.
func (c *connection) blockedAccess(ctx context.Context) error {
	router, ok := c.router.(AccessRouter)
	c.mu.Lock()
	target, status := c.target, c.workspace
	c.mu.Unlock()
	slow := status.State == stateLoading || status.State == stateDegraded && status.Failure.Code == contract.CodeTimeout
	if !ok || !slow || !target.selected() {
		return nil
	}
	err := router.Access(ctx, target)
	if err == nil {
		return nil
	}
	if _, _, blocked := safeFailure(err).BlockedAccess(); !blocked {
		return nil // The check did not finish, so it tells nothing about the load.
	}
	return err
}

// workspaceBinding returns the default workspace for a call of a Go tool. It waits
// for a load, and repeats a failed one: the caller may have repaired the
// project since then.
func (c *connection) workspaceBinding(ctx context.Context, tool string, partial bool) (Binding, error) {
	c.mu.Lock()
	if c.workspace.State == stateDegraded && time.Since(c.loadEnded) >= retryInterval && c.target.selected() {
		c.beginLoadLocked()
	}
	c.mu.Unlock()
	if err := c.settle(ctx, partial); err != nil {
		return nil, err
	}
	c.mu.Lock()
	timedOut := c.workspace.State == stateDegraded && c.workspace.Failure.Code == contract.CodeTimeout
	inactive, own := c.workspace.State == stateInactive, c.target
	c.mu.Unlock()
	if inactive {
		return nil, contract.NewWorkspaceInactive(c.served(ctx, own, modulesAround(ctx, c.selection.CWD)))
	}
	if timedOut {
		if err := c.blockedAccess(ctx); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	failed, status, binding := c.err, c.workspace, c.binding
	root, started := c.target.Root, c.loadStarted
	c.mu.Unlock()
	if failed != nil {
		return nil, failed
	}
	switch status.State {
	case stateAttached:
		return binding, nil
	case stateLoading:
		// This call has no partial answer, or it would not be here.
		meanwhile := slices.DeleteFunc(slices.Clone(c.sourceTools()), func(name string) bool { return name == tool })
		return nil, contract.NewWorkspaceLoading(status.Stage, c.loadTime(root, started), retryAfter, meanwhile)
	case stateDegraded:
		return nil, contract.NewWorkspaceUnavailable(*status.Failure, status.NextStep)
	default:
		return nil, contract.NewWorkspaceInactive(nil, 0)
	}
}

func isStale(err error) bool {
	failure, ok := errors.AsType[*contract.Error](err)
	return ok && failure.Data().Code == contract.CodeStaleGeneration
}

// reattach replaces a workspace that the service has retired, for example
// after a change of the project's configuration. The Go tools only read, so
// the caller can repeat its call once.
func (c *connection) reattach(ctx context.Context, stale Binding, params *mcp.CallToolParamsRaw, minimum uint64) (Binding, *mcp.CallToolResult, error) {
	c.mu.Lock()
	owner := c.binding == stale && !c.changed
	if owner {
		c.binding = nil
		c.beginLoadLocked()
	}
	c.mu.Unlock()
	if owner {
		c.releaseTemporary(stale)
	}
	return c.workspaceOrSource(ctx, params, minimum)
}

// catalogLocked lists the Go tools without asking the engine. The catalog
// stays complete while the project loads and after a failure, so a client that
// reads it once can use the tools later. Without a project of its own, a
// connection has only the tools that take a path.
func (c *connection) catalogLocked() []*mcp.Tool {
	tools := c.native
	if tools == nil {
		tools = nativeTools()
	}
	// An agent would only waste a call on a tool that is always refused.
	tools = slices.DeleteFunc(slices.Clone(tools), func(tool *mcp.Tool) bool {
		return editguard.NativeAudit()[tool.Name] == editguard.DeniedSubprocess
	})
	tools = slices.Insert(tools, 0, queryDefinition())
	if c.workspace.State == stateInactive {
		return withPath(tools)
	}
	if c.target.selected() {
		return loadedAtOnce(tools)
	}
	return tools
}

// Claude Code shows the tools of an MCP server only by name. The agent has to
// search for a definition before its first call, while grep is always ready.
// This key in the metadata of a tool loads the definition at the start.
const alwaysLoadKey = "anthropic/alwaysLoad"

// This tool answers the questions that agents ask most often about Go code.
// Each definition takes room in every request, so the others stay behind the
// search, and so do all tools in a directory without a Go project.
var frequentTools = []string{queryTool}

func loadedAtOnce(tools []*mcp.Tool) []*mcp.Tool {
	result := slices.Clone(tools)
	for i, tool := range result {
		if !slices.Contains(frequentTools, tool.Name) {
			continue
		}
		marked := *tool
		marked.Meta = maps.Clone(tool.Meta)
		if marked.Meta == nil {
			marked.Meta = mcp.Meta{}
		}
		marked.Meta[alwaysLoadKey] = true
		result[i] = &marked
	}
	return result
}

func (c *connection) resilientTools(ctx context.Context) []*mcp.Tool {
	timer := time.NewTimer(min(locateWait, patience(ctx)))
	defer timer.Stop()
	select {
	case <-c.located:
	case <-timer.C:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	tools := c.catalogLocked()
	c.listed = tools
	if c.workspace.State == stateLoading && c.lookup == nil && !c.target.selected() {
		// The launcher found no project, and the load is about to say so.
		tools = withPath(tools)
	}
	return withDir(tools, c.target.Root)
}

func (c *connection) workspaceStatus(ctx context.Context, raw json.RawMessage) (*mcp.CallToolResult, error) {
	var args map[string]any
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &args); err != nil || args == nil {
			return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, err)
		}
	}
	retry, valid := args["retry"].(bool)
	if len(args) != 0 && (len(args) != 1 || !valid) {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if retry {
		c.mu.Lock()
		if c.workspace.State == stateDegraded && c.target.selected() {
			c.beginLoadLocked()
		}
		c.mu.Unlock()
		if err := c.settle(ctx, false); err != nil {
			return nil, err
		}
	}
	c.mu.Lock()
	status := c.workspace
	started := c.loadStarted
	binding := c.binding
	status.Root = c.target.Root
	c.mu.Unlock()
	switch status.State {
	case stateLoading:
		status.ElapsedMillis = c.loadTime(status.Root, started).Milliseconds()
		status.NextStep = "Call the Go tool that you need. It waits for the project."
	case stateInactive:
		status.NextStep = "No default workspace. Use goplsd_contexts and goplsd_dispatch or launch with --root."
	default:
		status.Incomplete = Incomplete(binding)
	}
	if status.State == stateDegraded || status.ElapsedMillis > partialWait.Milliseconds() {
		if err := c.blockedAccess(ctx); err != nil {
			status.NextStep = safeFailure(err).Message
		}
	}
	data, err := json.Marshal(status)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}, StructuredContent: status}, nil
}
