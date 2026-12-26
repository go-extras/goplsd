package engine

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/gosdk"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
)

// Factory opens manager sessions that the embedded engine serves in this
// process. It implements [manager.Factory] without a backend executable.
//
// Each session runs the go command found on the PATH of its environment,
// which the profile starts with its Go executable's directory.
type Factory struct {
	options    Options
	runtimeDir string
	// opened and editors count the manager and editor sessions that the
	// factory has opened, for status and for tests that prove no backend
	// process served a workload.
	opened, editors atomic.Int64

	mu     sync.Mutex
	engine *Engine
	epoch  uint64
}

// NewFactory returns a factory whose engine uses options. runtimeDir is a
// private directory for workspace checks, and epoch the first backend epoch
// its sessions report.
func NewFactory(options Options, runtimeDir string, epoch uint64) (*Factory, error) {
	if !filepath.IsAbs(runtimeDir) || epoch == 0 ||
		options.CgoToolAdapter != "" && !filepath.IsAbs(options.CgoToolAdapter) {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	return &Factory{options: options, runtimeDir: runtimeDir, engine: New(options), epoch: epoch}, nil
}

// current returns the engine and epoch that new sessions use.
func (f *Factory) current() (*Engine, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.engine, f.epoch
}

// DrainShard starts a new epoch with a new engine after the manager has
// closed the shard's sessions, as a backend restart starts a new process.
// Sessions of other shards keep the engine they were opened on until they
// end. Packages shared between worktrees are keyed by content and stay
// valid across epochs.
func (f *Factory) DrainShard(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch++
	f.engine = New(f.options)
	return nil
}

// Status reports the current epoch and the core's work counters.
func (f *Factory) Status() any {
	_, epoch := f.current()
	return map[string]any{"engine": "embedded", "epoch": epoch, "work": ReadStats(),
		"sessions": map[string]int64{"opened": f.opened.Load(), "editors": f.editors.Load()}}
}

func resolveExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", err
	}
	return gosdk.Executable(path)
}

// Open initializes a keeper on a new engine session for spec.
func (f *Factory) Open(ctx context.Context, spec manager.Spec, generation uint64, subscriptions *watch.Set) (manager.Session, error) {
	engine, epoch := f.current()
	identity := contract.Identity{ContextID: spec.ContextID, Generation: generation, BackendEpoch: epoch}
	if err := checkGo(identity, spec.GoExecutable, spec.Environment); err != nil {
		return nil, err
	}
	cgo, err := observeCgo(ctx, spec, f.runtimeDir)
	if err != nil {
		return nil, contract.NewError(contract.CodeWorkspaceLoadFailed, identity, err)
	}
	spec.Environment, err = cgo.environment(spec.Environment, f.options.CgoToolAdapter)
	if err != nil {
		return nil, contract.NewError(contract.CodeWorkspaceLoadFailed, identity, errors.Join(err, cgo.release()))
	}
	environment := make(map[string]string, len(spec.Environment))
	for _, item := range spec.Environment {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	// Protect the saved-file keeper from the first Go query through the last
	// reload. The readiness check runs too late to prevent a go.work.sum
	// write during initialization. A configuration change replaces the keeper.
	overlay, release, err := gocommandguard.WorkspaceChecksumOverlay(ctx, f.runtimeDir, spec.Environment)
	if err != nil {
		return nil, contract.NewError(contract.CodeWorkspaceLoadFailed, identity, errors.Join(err, cgo.release()))
	}
	if overlay != "" {
		flags, err := checksumFlags(environment["GOFLAGS"], overlay)
		if err != nil {
			return nil, contract.NewError(contract.CodeWorkspaceLoadFailed, identity, errors.Join(err, cgo.release(), release()))
		}
		environment["GOFLAGS"] = flags
	}
	var watcher keeper.Watcher
	if subscriptions != nil {
		watcher = subscriptions
	}

	var lists *sessionLists
	if f.options.Sharing && subscriptions != nil {
		if scope, inventory, ok := subscriptions.Startup(); ok {
			lists = engine.lists.forSession(scope, inventory, true)
		}
	}
	serveCtx, stop := context.WithCancel(lists.context(context.Background()))
	server, conn := net.Pipe()
	served := make(chan error, 1)
	serve := engine.ServeLSP
	// Resolution has written GOWORK=off to the environment if there is no go.work
	// file, also for a profile that says nothing about it.
	alone := environment["GOWORK"] == "off" && len(spec.ModuleRoots) == 1 && spec.ModuleRoots[0] == spec.Root
	if core, ok := any(engine.core).(keeperServer); ok && f.options.Sharing && subscriptions != nil && alone {
		serve = core.ServeKeeper
	}
	go func() { served <- serve(serveCtx, server) }()
	client, err := keeper.New(conn, keeper.Options{Identity: identity, Root: spec.Root, Roots: []string{spec.Root},
		Environment: environment, Settings: spec.Configuration, Watcher: watcher})
	if err != nil {
		lists.drop()
		stop()
		return nil, errors.Join(err, server.Close(), cgo.release(), release())
	}
	s := &engineSession{engine: engine, keeper: client, spec: spec, runtimeDir: f.runtimeDir, lists: lists, alone: alone,
		identity: identity, stop: stop, served: served, closed: make(chan struct{}), cgo: cgo, releaseOverlay: release}
	s.sessionID, err = client.InitializeInProcess(ctx)
	if err != nil {
		lists.drop()
		client.Abort()
		stop()
		// Wait until the core stops using the cache. The connection ended
		// with the abort, so how it ended does not matter.
		ended := <-served
		_ = ended
		return nil, errors.Join(err, cgo.release(), release())
	}
	f.opened.Add(1)
	return s, nil
}

// GOFLAGS accepts quotes around a whole argument and has no escape
// sequences. Never turn whitespace in a runtime path into a second flag.
func checksumFlags(flags, overlay string) (string, error) {
	arg := "-overlay=" + overlay
	if strings.ContainsAny(arg, " \t\r\n") {
		switch {
		case !strings.ContainsRune(arg, '"'):
			arg = `"` + arg + `"`
		case !strings.ContainsRune(arg, '\''):
			arg = "'" + arg + "'"
		default:
			return "", errors.New("cannot quote workspace checksum overlay in GOFLAGS")
		}
	}
	if flags == "" {
		return arg, nil
	}
	return flags + " " + arg, nil
}

// engineSession is a keeper on an engine session.
type engineSession struct {
	engine     *Engine
	keeper     *keeper.Client
	sessionID  string
	spec       manager.Spec
	runtimeDir string
	stop       context.CancelFunc
	served     chan error
	// cgo is nil when disabled in the session profile.
	cgo            *cgoInputs
	releaseOverlay func() error
	lists          *sessionLists // nil without sharing
	alone          bool          // a single module without a go.work file

	mu       sync.Mutex
	identity contract.Identity
	gaps     *supervisor.Gaps // packages that did not load completely, or nil

	closeOnce sync.Once
	closed    chan struct{}
	closeErr  error
}

// closeTimeout bounds the cleanup of a closed session.
const closeTimeout = 5 * time.Second

func (s *engineSession) Identity() contract.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity
}

func (s *engineSession) Done() <-chan struct{} { return s.keeper.Done() }
func (s *engineSession) Err() error            { return s.keeper.Err() }

func (s *engineSession) NotifyChanges(ctx context.Context, events []watch.Event) error {
	converted := make([]keeper.FileEvent, len(events))
	for i, event := range events {
		converted[i] = keeper.FileEvent{URI: event.URI, Type: event.Type}
	}
	err := s.keeper.NotifyChanges(ctx, converted)
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		// The keeper stamps its failures with the identity it was opened
		// with; a reconcile has since moved the session to a later
		// generation.
		return contract.NewError(failure.Data().Code, s.Identity(), failure)
	}
	return err
}

// Navigate answers a saved-file definition or references query on the
// session's keeper, which Hybrid uses when the index refuses a query.
func (s *engineSession) Navigate(ctx context.Context, query keeper.Navigation) ([]keeper.Location, error) {
	return s.keeper.Navigate(ctx, query)
}

// SnapshotCurrent reports whether inputs outside the checkout inventory are
// unchanged. A cgo session verifies its launchers, selected preamble headers,
// named flag inputs, and effective pkg-config results.
func (s *engineSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	if s.currentGaps().Repaired() {
		return false, nil
	}
	return s.cgo.current(ctx)
}

// SameSnapshotInputs reports whether the cgo inputs of two inventories are the
// same. SnapshotCurrent finds the changes that the inventories do not show, and
// the manager compares the other inputs.
func (s *engineSession) SameSnapshotInputs(before, after watch.Snapshot) bool {
	return s.cgo == nil || !s.cgo.changed(before, after)
}

// CheckoutOnly reports that SnapshotCurrent just checks for cancellation.
// Even without a compiler invocation a cgo session can depend on external
// launcher or configuration inputs.
func (s *engineSession) CheckoutOnly() bool {
	return s.cgo == nil
}

// A private saved-file keeper reads diagnostics through MCP. Editor streams
// always use ServeLSP and receive their normal push notifications.
type keeperServer interface {
	ServeKeeper(context.Context, net.Conn) error
}

// Incomplete describes the packages that did not load completely.
func (s *engineSession) Incomplete() *contract.Incomplete {
	return s.currentGaps().Report()
}

func (s *engineSession) currentGaps() *supervisor.Gaps {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gaps
}

func (s *engineSession) inspect(ctx context.Context, identity contract.Identity) (*supervisor.Gaps, error) {
	return supervisor.InspectWorkspace(ctx, s.runtimeDir, supervisor.SessionSpec{Identity: identity, Root: s.spec.Root,
		Roots: []string{s.spec.Root}, ModuleRoots: s.spec.ModuleRoots, Environment: s.spec.Environment,
		GoExecutable: s.spec.GoExecutable, Settings: s.spec.Configuration})
}

// SettleLoad shares the package list with other sessions if nobody has written
// to the checkout during the load.
func (s *engineSession) SettleLoad(ctx context.Context, before, after watch.Snapshot) {
	s.lists.settle(ctx, before, after)
}

// cleanLoad reports whether the core has a complete package list without
// errors for the only module of the session, and no package needs cgo. A
// second list from the go command would then show nothing new.
func (s *engineSession) cleanLoad() bool {
	return s.alone && s.engine.core.CleanInitialLoad(s.sessionID, s.spec.Root)
}

// Barrier waits for the end of the initial load and checks its packages.
func (s *engineSession) Barrier(ctx context.Context) error {
	identity := s.Identity()
	if err := s.keeper.AwaitInitialLoad(ctx); err != nil {
		code := contract.CodeWorkspaceLoadFailed
		if errors.Is(err, keeper.ErrInitialLoadInterrupted) {
			code = contract.CodeBackendFailure
		}
		return contract.NewError(code, identity, err)
	}
	err := ctx.Err()
	if err == nil && !s.cleanLoad() {
		var gaps *supervisor.Gaps
		gaps, err = s.inspect(ctx, identity)
		if err == nil {
			s.mu.Lock()
			s.gaps = gaps
			s.mu.Unlock()
		}
	}
	if err != nil {
		code := contract.CodeWorkspaceLoadFailed
		if typed, ok := errors.AsType[*contract.Error](err); ok {
			code = typed.Data().Code
		}
		return contract.NewError(code, identity, err)
	}
	if s.cgo != nil {
		current, err := s.SnapshotCurrent(ctx)
		if !current || err != nil {
			return contract.NewError(contract.CodeNotReady, identity, err)
		}
	}
	select {
	case <-s.Done():
		return contract.NewError(contract.CodeBackendFailure, identity, s.Err())
	default:
	}
	return nil
}

// Connect serves the session's native MCP tools to a new client over an
// in-memory transport.
func (s *engineSession) Connect(ctx context.Context) (manager.Client, error) {
	return connectMCP(ctx, s.engine, s.sessionID, s.Identity())
}

// connectMCP leases a client on the native MCP tools of an engine session
// over an in-memory transport.
func connectMCP(ctx context.Context, engine *Engine, sessionID string, identity contract.Identity) (manager.Client, error) {
	server := engine.MCPServer(sessionID)
	if server == nil {
		return nil, contract.NewError(contract.CodeBackendFailure, identity, errors.New("the engine session ended"))
	}
	return newMCPClient(ctx, server, identity)
}

// ReconcileSnapshot moves a live session to a successor generation once
// every preceding change notification has been processed.
func (s *engineSession) ReconcileSnapshot(ctx context.Context, generation uint64, previousInputs, inputs watch.Snapshot, inspect func(context.Context, manager.SnapshotLookup), validate watch.SnapshotValidation) error {
	if s.cgo != nil && s.cgo.changed(previousInputs, inputs) {
		// Generated cgo files in this session's build cache may be stale.
		return manager.ErrReplaceSession
	}
	gaps := s.currentGaps()
	if gaps.Repaired() {
		// The engine keeps a failed import until a module file changes.
		return manager.ErrReplaceSession
	}
	previous := s.Identity()
	if inspect != nil || generation <= previous.Generation {
		return contract.NewError(contract.CodeStaleGeneration, previous, nil)
	}
	var state struct {
		Current string `json:"currentClientID"`
	}
	if err := s.keeper.Call(ctx, "gopls/sessions", nil, &state); err != nil {
		return contract.NewError(contract.CodeBackendFailure, previous, err)
	}
	if state.Current != s.sessionID {
		return contract.NewError(contract.CodeStaleGeneration, previous, nil)
	}
	if err := validate(ctx, nil); err != nil {
		return err
	}
	if s.cgo != nil {
		current, err := s.SnapshotCurrent(ctx)
		if err != nil {
			return err
		}
		if !current {
			return manager.ErrReplaceSession
		}
	}
	if gapsTouched(gaps, previousInputs, inputs) {
		updated, err := s.inspect(ctx, previous)
		if cause := ctx.Err(); cause != nil {
			code := contract.CodeCancelled
			if errors.Is(cause, context.DeadlineExceeded) {
				code = contract.CodeTimeout
			}
			return contract.NewError(code, previous, cause)
		}
		if err != nil {
			return manager.ErrReplaceSession
		}
		gaps = updated
	}
	select {
	case <-s.Done():
		return contract.NewError(contract.CodeBackendFailure, previous, s.Err())
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity != previous {
		return contract.NewError(contract.CodeStaleGeneration, previous, nil)
	}
	s.gaps = gaps
	s.identity.Generation = generation
	return nil
}

// gapsTouched reports whether a file that caused a gap was changed or removed.
func gapsTouched(gaps *supervisor.Gaps, previous, current watch.Snapshot) bool {
	if gaps == nil {
		return false
	}
	for path, before := range previous.Entries {
		if after, ok := current.Entries[path]; gaps.Mentions(path) && (!ok || !after.SameContent(before)) {
			return true
		}
	}
	return false
}

// Close shuts the keeper down and waits for the engine to end the session.
// Close ends the session. The first call starts a cleanup with its own
// deadline; every caller waits for it only as long as its own context
// allows.
func (s *engineSession) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		go func() {
			defer close(s.closed)
			cleanup, cancel := context.WithTimeout(context.Background(), closeTimeout)
			defer cancel()
			s.lists.drop()
			err := s.keeper.Close(cleanup)
			s.stop()
			select {
			case served := <-s.served:
				// The engine reports how the connection ended, which a close
				// always does.
				_ = served
			case <-cleanup.Done():
				err = errors.Join(err, cleanup.Err())
			}
			s.closeErr = errors.Join(err, s.cgo.release(), s.releaseOverlay())
		}()
	})
	select {
	case <-s.closed:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// mcpClient is one downstream lease on a session's native MCP tools.
