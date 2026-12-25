// Package service joins private IPC, durable registrations and lazy contexts.
package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/access"
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/hostusage"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/workspace"
)

const ProtocolVersion = 1
const SocketName = "broker.sock"

type Config struct {
	InstanceID      string
	RuntimeDir      string
	ConfigDir       string
	Go              string
	Environment     []string
	BackendIdentity string
	Limits          manager.Options
	Logger          *slog.Logger
	// ArtifactStore overrides the default private store directory in Run.
	// An explicit path must identify an existing private directory.
	ArtifactStore string
	// DisableArtifactStore skips persistence in Run.
	DisableArtifactStore bool

	persister *semanticindex.Persister
	// artifactStoreUnavailable says why the service runs without the
	// configured artifact store.
	artifactStoreUnavailable string
}

// Request is the bounded management envelope. MCP uses it only to select a
// connection; after the acknowledgement the socket carries pure MCP lines.
type Request struct {
	ExpectedInstance string           `json:"expectedInstance,omitempty"`
	Version          int              `json:"version"`
	Operation        string           `json:"operation"`
	Selection        bridge.Selection `json:"selection,omitzero"`
	ID               string           `json:"id,omitempty"`
	Revision         uint64           `json:"revision,omitempty"`
	Config           *project.Config  `json:"config,omitempty"`
	Offset           int              `json:"offset,omitempty"`
	Limit            int              `json:"limit,omitempty"`
	IncludePaths     bool             `json:"includePaths,omitempty"`
	Executable       string           `json:"executable,omitempty"`
	Manifest         string           `json:"manifest,omitempty"`
	ClientName       string           `json:"clientName,omitempty"`
	// Lookup names an MCP connection whose launcher is still looking for the
	// project. The launcher repeats it in mcp.select with the answer.
	Lookup    string `json:"lookup,omitempty"`
	Preparing bool   `json:"preparing,omitempty"`
	Failed    bool   `json:"failed,omitempty"`
	// Automatic marks a project.add that no user asked for.
	Automatic bool `json:"automatic,omitempty"`
}

type Response struct {
	Version  int               `json:"version"`
	Result   any               `json:"result,omitempty"`
	Error    *contract.Failure `json:"error,omitempty"`
	Choices  []bridge.Choice   `json:"choices,omitempty"`
	Conflict *project.Conflict `json:"conflict,omitempty"`
}

type ContextRecord struct {
	Context workspace.Context
	Used    time.Time
	Pins    int
	token   *recordToken
	// refreshes counts resolutions stored in this record.
	refreshes uint64
}

// Tokens distinguish two cache incarnations with the same context ID.
type recordToken [1]byte

type scopeGate struct {
	ready chan struct{}
	users int
}
type RemovedContext struct {
	ContextID string `json:"contextId"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
}

type Service struct {
	config        Config
	started       time.Time
	registry      *project.Registry
	resolver      *workspace.Resolver
	manager       *manager.Manager
	index         *indexPool
	editors       *editor.Registry
	observer      *Observer
	mu            sync.Mutex
	contexts      map[string]ContextRecord
	scopeGates    map[string]*scopeGate
	removed       []RemovedContext
	connections   map[net.Conn]struct{}
	lookups       map[string]chan bridge.Lookup
	workers       sync.WaitGroup
	searchSlots   chan struct{}
	sourceSlots   chan struct{}
	leftOut       leftOutCache
	ahead         loadsAhead
	access        access.Prober
	backendStatus func() any
	// backendUsage samples owned backend processes. The embedded engine has none.
	backendUsage    func() ([]supervisor.BackendUsage, hostusage.Children, bool)
	upgrade         func(context.Context, string, string) error
	backendIdentity func() string
	// embedded reports that sessions run on the in-process engine rather
	// than on backend processes.
	embedded        bool
	upgrading       bool
	operations      int
	operationsDone  chan struct{}
	stopServing     context.CancelFunc
	shutdownStarted bool
}

func New(config Config, factory manager.Factory) (*Service, error) {
	if factory == nil || config.RuntimeDir == "" || config.ConfigDir == "" || config.BackendIdentity == "" || len(config.InstanceID) > 256 || strings.ContainsAny(config.InstanceID, "\r\n\x00") {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	registry, err := project.Open(config.ConfigDir)
	if err != nil {
		return nil, err
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	observer := NewObserver(config.Logger)
	index, err := newIndexPool(config.Limits, config.persister)
	if err != nil {
		return nil, err
	}
	index.storeUnavailable = config.artifactStoreUnavailable
	contexts, err := manager.New(&observedFactory{Factory: factory, observer: observer, index: index}, config.Limits)
	if err != nil {
		return nil, err
	}
	return &Service{config: config, started: time.Now(), registry: registry, resolver: workspace.NewResolver(config.Go, config.Environment), manager: contexts, index: index, observer: observer, contexts: make(map[string]ContextRecord), connections: make(map[net.Conn]struct{}), searchSlots: make(chan struct{}, min(4, config.Limits.MaxConcurrent)), sourceSlots: make(chan struct{}, maxSourceAnswers)}, nil
}

func (s *Service) identity() string {
	if s.backendIdentity != nil {
		return s.backendIdentity()
	}
	return s.config.BackendIdentity
}

func (s *Service) admitOperation(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.upgrading {
		s.mu.Unlock()
		return nil, failure(contract.CodeNotReady, nil)
	}
	if s.operations == 0 {
		s.operationsDone = make(chan struct{})
	}
	s.operations++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.operations--
			if s.operations == 0 {
				close(s.operationsDone)
			}
			s.mu.Unlock()
		})
	}, nil
}

func (s *Service) pauseAdmission(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.upgrading {
		s.mu.Unlock()
		return nil, failure(contract.CodeOverloaded, nil)
	}
	s.upgrading = true
	done := s.operationsDone
	idle := s.operations == 0
	s.ahead.pause() // No client waits for these.
	s.mu.Unlock()
	resume := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.upgrading = false
		s.ahead.resume() // before another operation can pause them
	}
	if idle {
		return resume, nil
	}
	select {
	case <-ctx.Done():
		resume()
		return nil, ctx.Err()
	case <-done:
		return resume, nil
	}
}

func (s *Service) Serve(ctx context.Context) (err error) {
	if err := localipc.Prepare(s.config.RuntimeDir); err != nil {
		return err
	}
	lock, err := localipc.Lock(s.config.RuntimeDir, "broker.lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	listener, err := localipc.Listen(s.config.RuntimeDir, SocketName)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, listener.Close()) }()
	return s.serveConnections(ctx, listener)
}

// Returning from this loop always joins connection workers. Serve keeps both
// listener and singleton lock owned until this function has completed.
func (s *Service) serveConnections(parent context.Context, listener net.Listener) (err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	s.mu.Lock()
	s.stopServing = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stopServing = nil
		s.mu.Unlock()
	}()
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		if err := listener.Close(); err != nil {
			s.logClose(err)
		}
		s.closeConnections()
	})
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	s.workers.Go(func() {
		forgetPeriodically(ctx, forgetInterval, func() {
			s.forgetRemovedRoots()
			if err := s.forgetWorktrees(ctx); err != nil && ctx.Err() == nil {
				s.config.Logger.Warn("registrations of deleted worktrees remain", "error", err)
			}
		})
	})
	if s.embedded {
		s.workers.Go(func() {
			reclaimIdleMemory(ctx, func() (idleGeneration, bool) { return s.idleGeneration(time.Now()) }, func() {
				// Drop what removed worktrees held before the pages go back.
				s.forgetRemovedRoots()
				releaseIdleMemory()
			})
		})
	}
	slots := make(chan struct{}, 64)
	for {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			if ctx.Err() != nil {
				break
			}
			err = acceptErr
			break
		}
		select {
		case slots <- struct{}{}:
			s.mu.Lock()
			s.connections[conn] = struct{}{}
			s.mu.Unlock()
			s.workers.Go(func() {
				defer func() { <-slots; s.mu.Lock(); delete(s.connections, conn); s.mu.Unlock(); s.closeConnection(conn) }()
				s.handle(ctx, conn)
			})
		default:
			s.closeConnection(conn)
		}
	}
	cancel()
	s.closeConnections()
	s.workers.Wait()
	return err
}

func (s *Service) closeConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.connections {
		s.closeConnection(conn)
	}
}

func (s *Service) closeConnection(conn net.Conn) {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		s.logClose(err)
	}
}
func (s *Service) logClose(err error) {
	s.config.Logger.Warn("transport_close", "code", failureData(err).Code)
}

func (s *Service) Close(ctx context.Context) error {
	s.closeConnections()
	var editorErr error
	if s.editors != nil {
		editorErr = s.editors.Close(ctx)
	}
	return errors.Join(editorErr, s.manager.Close(ctx))
}

func (s *Service) handle(parent context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return
	}
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadSlice('\n')
	if err != nil || len(line) > bridge.MaxFrame {
		return
	}
	var request Request
	if err := decode(line, &request); err != nil {
		s.respond(conn, Response{Version: ProtocolVersion, Error: failureData(err)})
		return
	}
	if request.Version != ProtocolVersion {
		s.respond(conn, Response{Version: ProtocolVersion, Error: failureData(failure(contract.CodeInvalidConfiguration, nil))})
		return
	}
	if request.ExpectedInstance != "" && request.ExpectedInstance != s.config.InstanceID {
		s.respond(conn, Response{Version: ProtocolVersion, Error: failureData(failure(contract.CodePermissionDenied, nil))})
		return
	}
	if request.Operation == "lsp" {
		s.forwardEditor(ctx, conn, reader, request)
		return
	}
	if request.Operation == "project.load" {
		// The reply does not wait for the load, and the load does not depend on
		// this connection.
		if s.respond(conn, Response{Version: ProtocolVersion, Result: map[string]string{"action": "requested"}}) {
			s.closeConnection(conn)
			if err := s.LoadAhead(parent, request.Selection.Root); err != nil {
				s.config.Logger.Info("load_ahead", "code", failureData(err).Code)
			}
		}
		return
	}
	if request.Operation == "mcp" {
		var lookup chan bridge.Lookup
		if request.Lookup != "" {
			var err error
			if lookup, err = s.openLookup(request.Lookup); err != nil {
				s.respond(conn, Response{Version: ProtocolVersion, Error: failureData(err)})
				return
			}
			defer s.closeLookup(request.Lookup)
		}
		if !s.respond(conn, Response{Version: ProtocolVersion, Result: map[string]bool{"connected": true}}) {
			return
		}
		if err := conn.SetDeadline(time.Time{}); err != nil {
			return
		}
		if err := bridge.RunWithLookup(ctx, bridge.NewTransport(conn, reader), s, request.Selection, lookup, s.observer, s.config.Limits.RequestTimeout, s.config.Limits.InitializationTimeout); err != nil {
			s.config.Logger.Info("client_closed", "code", failureData(err).Code)
		}
		return
	}
	if err := conn.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		return
	}
	ctx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	response := s.Control(ctx, request)
	s.respond(conn, response)
	if request.Operation == "shutdown" {
		// Publish the successful drain acknowledgement before closing this
		// authenticated connection and the listener. Clients wait for the
		// service manager to confirm process exit separately.
		s.mu.Lock()
		stopServing := s.stopServing
		started := s.shutdownStarted
		s.mu.Unlock()
		if started && stopServing != nil {
			stopServing()
		}
	}
}

func (s *Service) respond(conn net.Conn, response Response) bool {
	data, err := json.Marshal(response)
	if err != nil || len(data)+1 > 4<<20 {
		data, err = json.Marshal(Response{Version: ProtocolVersion, Error: failureData(failure(contract.CodeResourceExhausted, nil))})
		if err != nil {
			return false
		}
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return false
	}
	_, err = conn.Write(append(data, '\n'))
	return err == nil
}

func failure(code contract.Code, err error) *contract.Error {
	return contract.NewError(code, contract.Identity{}, err)
}
func failureData(err error) *contract.Failure {
	if typed, ok := errors.AsType[*contract.Error](err); ok {
		value := typed.Data()
		return &value
	}
	if errors.Is(err, context.DeadlineExceeded) {
		value := failure(contract.CodeTimeout, err).Data()
		return &value
	}
	if errors.Is(err, context.Canceled) {
		value := failure(contract.CodeCancelled, err).Data()
		return &value
	}
	value := failure(contract.CodeBackendFailure, err).Data()
	return &value
}

func decode(data []byte, value any) error {
	decoder := json.NewDecoder(bytesReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return failure(contract.CodeInvalidConfiguration, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return failure(contract.CodeInvalidConfiguration, err)
	}
	return nil
}

// Dial opens only the authenticated per-user broker socket.
func Dial(ctx context.Context, runtimeDir string) (net.Conn, error) {
	return localipc.Dial(ctx, filepath.Join(runtimeDir, SocketName))
}
