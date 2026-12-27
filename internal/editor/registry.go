// Package editor owns transparent LSP sessions and explicit, epoch-bound agent
// attachments. Saved-file keepers are separate and are never used for overlays.
package editor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

type Info struct {
	Handle           string            `json:"handle"`
	ContextID        string            `json:"contextId"`
	ProjectID        string            `json:"projectId"`
	ShardKey         string            `json:"shardKey"`
	Root             string            `json:"root"`
	Client           string            `json:"client"`
	ProfileKey       string            `json:"profileKey"`
	Identity         contract.Identity `json:"identity"`
	NativeSession    string            `json:"nativeSession,omitempty"`
	State            string            `json:"state"`
	DocumentSequence uint64            `json:"documentSequence"`
	DiskSequence     uint64            `json:"diskSequence"`
	DiskProofs       uint64            `json:"diskProofs"`
	DiskScans        uint64            `json:"diskScans"`
	DiskHashedBytes  int64             `json:"diskHashedBytes"`
	DiskReusedBytes  int64             `json:"diskReusedBytes"`
	Clients          int               `json:"clients"`
	// ClientIDs lists the generated ID of each attached agent, once per
	// binding.
	ClientIDs []string `json:"clientIds,omitempty"`
}

// Registry owns all sessions until Open returns. Counts include initialization
// and draining, so churn cannot bypass the configured live-session bound.
type Registry struct {
	mu           sync.Mutex
	backend      Backend
	logger       *slog.Logger
	limits       manager.Options
	sessions     map[string]*session
	closed       bool
	generation   uint64
	initializing chan struct{}
	ready        func(projectID string)
	observe      ObserveCheckout
}

// ObserveCheckout returns an observation of a pinned scope that reports each
// scan.
type ObserveCheckout func(options watch.Options, onScan func(watch.Snapshot)) *watch.Observation[watch.Snapshot]

// ShareCheckouts lets the sessions use the walks and the watches of other users
// of the same checkouts. Set it before the first Open.
func (r *Registry) ShareCheckouts(observe ObserveCheckout) { r.observe = observe }

// OnReady sets a function that runs once for each session whose workspace
// has loaded. Set it before the first Open. It must not call the registry.
func (r *Registry) OnReady(ready func(projectID string)) { r.ready = ready }

func New(backend Backend, limits manager.Options, logger *slog.Logger) (*Registry, error) {
	if backend == nil || limits.MaxContexts < 1 || limits.MaxInitializations < 1 || limits.MaxPending < 1 || limits.MaxPendingPerClient < 1 || limits.MaxQueuedBytes < 1 || limits.MaxResultBytes < 1 || limits.RequestTimeout <= 0 || limits.InitializationTimeout <= 0 || limits.CloseTimeout <= 0 || limits.PollInterval <= 0 {
		return nil, fail(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Registry{backend: backend, logger: logger, limits: limits, sessions: make(map[string]*session), initializing: make(chan struct{}, limits.MaxInitializations),
		observe: func(options watch.Options, onScan func(watch.Snapshot)) *watch.Observation[watch.Snapshot] {
			return watch.NewCheckoutSnapshotObservation(options, watch.Snapshot{}, onScan)
		}}, nil
}

func fail(code contract.Code, identity contract.Identity, err error) *contract.Error {
	if errors.Is(err, context.Canceled) {
		code = contract.CodeCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		code = contract.CodeTimeout
	}
	return contract.NewError(code, identity, err)
}

func token() (string, error) {
	var b [24]byte
	_, err := rand.Read(b[:])
	return "editor-" + hex.EncodeToString(b[:]), err
}

// Open forwards one connection until EOF, cancellation, or a bounded protocol
// failure. admitted runs after reservation is visible to all close operations;
// service upgrade can safely release its admission fence at that exact point.
func (r *Registry) Open(parent context.Context, spec manager.Spec, clientName string, conn net.Conn, admitted func()) (resultErr error) {
	if conn == nil {
		return fail(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	handle, err := token()
	if err != nil {
		return err
	}
	data, err := json.Marshal(spec.Configuration)
	if err != nil {
		return err
	}
	var settings map[string]any
	if err = json.Unmarshal(data, &settings); err != nil {
		return err
	}
	spec.Configuration = settings
	ctx, cancel := context.WithCancel(parent)
	s := newSession(r, spec, handle, clientName, conn, ctx, cancel)
	r.mu.Lock()
	if r.closed || len(r.sessions) >= r.limits.MaxContexts {
		r.mu.Unlock()
		cancel()
		return fail(contract.CodeOverloaded, contract.Identity{}, nil)
	}
	r.generation++
	s.info.Identity = contract.Identity{ContextID: spec.ContextID, Generation: r.generation}
	r.sessions[handle] = s
	r.mu.Unlock()
	defer func() {
		cancel()
		if s.refreshInputs != nil {
			s.refreshInputs.Close()
		}
		resultErr = errors.Join(resultErr, s.closeTransports())
		if s.changeSource != nil {
			resultErr = errors.Join(resultErr, s.changeSource.Close())
		}
		s.workers.Wait()
		resultErr = errors.Join(resultErr, s.closeBindings())
		r.mu.Lock()
		delete(r.sessions, handle)
		r.mu.Unlock()
		close(s.done)
	}()
	if admitted != nil {
		admitted()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		if err := s.closeTransports(); err != nil {
			select {
			case s.errors <- err:
			default:
			}
		}
	})
	defer stop()
	startup, stopStartup := context.WithTimeout(ctx, r.limits.InitializationTimeout)
	defer stopStartup()
	select {
	case r.initializing <- struct{}{}:
	case <-startup.Done():
		return startup.Err()
	}
	var released sync.Once
	release := func() { released.Do(func() { <-r.initializing }) }
	defer release()
	if err := s.start(startup); err != nil {
		return err
	}
	return s.run(ctx, startup, release)
}

// IdleGeneration reports the last editor generation and whether every
// editor has finished, including startup and transport cleanup.
func (r *Registry) IdleGeneration() (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.generation, !r.closed && len(r.sessions) == 0
}

// LastUse returns when an editor last sent a message or an agent last used its
// session. It reports false while a request or a start runs, and without
// editors.
func (r *Registry) LastUse() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var last time.Time
	for _, s := range r.sessions {
		s.mu.Lock()
		used, busy := s.used, s.info.State != "ready" || len(s.pending) != 0 || s.pendingCalls != 0
		s.mu.Unlock()
		if busy {
			return time.Time{}, false
		}
		if used.After(last) {
			last = used
		}
	}
	return last, !r.closed && len(r.sessions) != 0
}

func (r *Registry) List() []Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]Info, 0, len(r.sessions))
	for _, s := range r.sessions {
		s.mu.Lock()
		info := s.info
		info.Clients = len(s.bindings)
		for binding := range s.bindings {
			info.ClientIDs = append(info.ClientIDs, binding.clientID)
		}
		slices.Sort(info.ClientIDs)
		s.mu.Unlock()
		result = append(result, info)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Handle < result[j].Handle })
	return result
}
func (r *Registry) Lookup(handle string) (Info, error) {
	r.mu.Lock()
	s := r.sessions[handle]
	r.mu.Unlock()
	if s == nil {
		return Info{}, fail(contract.CodeStaleGeneration, contract.Identity{}, nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.shutdown {
		return Info{}, fail(contract.CodeStaleGeneration, s.info.Identity, nil)
	}
	return s.info, nil
}
func (r *Registry) Attach(ctx context.Context, handle, clientID string) (*Binding, error) {
	r.mu.Lock()
	s := r.sessions[handle]
	r.mu.Unlock()
	if s == nil {
		return nil, fail(contract.CodeStaleGeneration, contract.Identity{}, nil)
	}
	return s.attach(ctx, clientID)
}
func (r *Registry) closeSelected(ctx context.Context, predicate func(*session) bool) error {
	r.mu.Lock()
	var sessions []*session
	for _, s := range r.sessions {
		if predicate(s) {
			sessions = append(sessions, s)
			s.cancel()
		}
	}
	r.mu.Unlock()
	for _, s := range sessions {
		select {
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
func (r *Registry) CloseContext(ctx context.Context, id string) error {
	return r.closeSelected(ctx, func(s *session) bool { return s.spec.ContextID == id })
}
func (r *Registry) CloseShard(ctx context.Context, key string) error {
	return r.closeSelected(ctx, func(s *session) bool { return s.spec.ShardKey == key })
}
func (r *Registry) Close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return r.closeSelected(ctx, func(*session) bool { return true })
}
