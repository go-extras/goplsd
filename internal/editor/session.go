package editor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
)

type envelope struct {
	key     string
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// queuedFrame is an editor request or notification that waits for dispatch.
// The queue keeps only the frame's bytes: decoding copies the params, which
// would double the memory of a queued didOpen. Dispatch decodes the frame
// again into message.
type queuedFrame struct {
	raw     []byte
	message envelope
	arrived time.Time
}

// queuedFrameOverhead is charged to the queue budget for each frame on top
// of its size. It covers the queue entry, so a stream of tiny frames cannot
// hold more than MaxQueuedBytes/1 KiB entries.
const queuedFrameOverhead = 1 << 10

func (q queuedFrame) charge() int64 { return int64(len(q.raw)) + queuedFrameOverhead }

type requestState struct {
	id        json.RawMessage
	method    string
	buildRev  uint64
	editKind  string
	documents map[string]editguard.Document
	inventory watch.Snapshot
}
type callbackState struct {
	method string
	id     json.RawMessage
}

type session struct {
	registry       *Registry
	spec           manager.Spec
	info           Info
	ctx            context.Context
	cancel         context.CancelFunc
	down           net.Conn
	reader         *bufio.Reader
	upstream       Upstream
	buildInputs    *editorBuildInputs
	clientSettings map[string]any // guarded by mu after startup
	done           chan struct{}
	ready          chan struct{}
	readyOnce      sync.Once
	workers        sync.WaitGroup
	errors         chan error
	queue          []queuedFrame // editor frames in arrival order, guarded by mu
	queueReady     chan struct{} // wakes dispatch after the reader queues a frame
	queueSpace     chan struct{} // wakes the reader after dispatch takes a frame
	op             chan struct{}
	upWrite        chan struct{}
	downWrite      chan struct{}
	mu             sync.Mutex
	initID         string
	initResult     json.RawMessage
	shutdown       bool
	pending        map[string]requestState
	queuedIDs      map[string]bool
	callbacks      map[string]callbackState
	internal       map[string]chan envelope
	next           uint64
	queuedBytes    int64 // charge of the frames in queue
	documents      map[string]editguard.Document
	inventory      watch.Snapshot
	diskUnstable   bool
	loadSettled    bool           // the upstream knows about changes during its load
	fencedDisk     watch.Snapshot // last fenced inventory while a stable observation is pending
	watchOptions   watch.Options
	refreshInputs  *watch.Observation[watch.Snapshot]
	changeSource   watch.ChangeSource
	used           time.Time         // last message of the editor or call of an agent, guarded by mu
	observed       time.Time         // last periodic observation, used only by poll
	clientURIs     map[string]string // Windows native URI to client spelling, guarded by mu
	editorRoot     string            // validated original spelling used by this LSP client
	bindings       map[*Binding]struct{}
	pendingCalls   int
	callBytes      int64
	deliveryEpoch  context.Context
	deliveryCancel context.CancelFunc
}

func newSession(r *Registry, spec manager.Spec, handle, name string, conn net.Conn, ctx context.Context, cancel context.CancelFunc) *session {
	epoch, stop := context.WithCancel(ctx)
	return &session{registry: r, spec: spec, info: Info{Handle: handle, ContextID: spec.ContextID, ProjectID: spec.ProjectID, ShardKey: spec.ShardKey, Root: spec.Root, Client: name, ProfileKey: spec.ProfileKey, State: "initializing"}, ctx: ctx, cancel: cancel, down: conn, reader: bufio.NewReaderSize(conn, lspwire.MaxHeader), done: make(chan struct{}), ready: make(chan struct{}), errors: make(chan error, 4), queueReady: make(chan struct{}, 1), queueSpace: make(chan struct{}, 1), op: make(chan struct{}, 1), upWrite: make(chan struct{}, 1), downWrite: make(chan struct{}, 1), pending: make(map[string]requestState), queuedIDs: make(map[string]bool), callbacks: make(map[string]callbackState), internal: make(map[string]chan envelope), documents: make(map[string]editguard.Document), bindings: make(map[*Binding]struct{}), used: time.Now(), deliveryEpoch: epoch, deliveryCancel: stop}
}
func (s *session) identity() contract.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info.Identity
}
func (s *session) failure(code contract.Code, err error) error { return fail(code, s.identity(), err) }

// ErrProtocol marks an error that the editor's own messages caused. It says
// nothing about the workspace.
var ErrProtocol = errors.New("invalid editor message")

func (s *session) protocolFailure(err error) error {
	return s.failure(contract.CodeInvalidConfiguration, errors.Join(ErrProtocol, err))
}
func (s *session) closeTransports() error {
	s.mu.Lock()
	up := s.upstream
	s.mu.Unlock()
	err := s.down.Close()
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	if up != nil {
		err = errors.Join(err, up.Close())
	}
	return err
}
func (s *session) sendError(err error) {
	select {
	case s.errors <- err:
	default:
	}
	s.cancel()
}
func parse(raw []byte) (envelope, error) {
	var message envelope
	if err := json.Unmarshal(raw, &message); err != nil {
		return envelope{}, err
	}
	if message.JSONRPC != "2.0" || len(message.ID) > 256 || (message.Method == "" && (len(message.ID) == 0 || (len(message.Result) == 0) == (len(message.Error) == 0))) {
		return envelope{}, errors.New("invalid LSP envelope")
	}
	if len(message.ID) > 0 {
		key, err := idKey(message.ID)
		if err != nil {
			return envelope{}, err
		}
		message.key = key
	}
	return message, nil
}

func validClientKind(message envelope) bool {
	switch message.Method {
	case "initialize", "shutdown":
		return len(message.ID) != 0
	case "initialized", "exit", "$/cancelRequest", "$/setTrace", "$/progress", "window/workDoneProgress/cancel", "textDocument/willSave":
		return len(message.ID) == 0
	default:
		return len(message.ID) == 0 || !strings.HasPrefix(message.Method, "textDocument/did") && !strings.HasPrefix(message.Method, "workspace/did")
	}
}

// JSON-RPC IDs have typed value identity, independent of their JSON escaping.
// The pinned native implementation accepts signed integral numeric IDs.
func idKey(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", errors.New("missing JSON-RPC ID")
	}
	if raw[0] == '"' {
		var id string
		if err := json.Unmarshal(raw, &id); err != nil {
			return "", err
		}
		return "s:" + id, nil
	}
	number, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return "", errors.New("native LSP requires an integer or string request ID")
	}
	return "n:" + strconv.FormatInt(number, 10), nil
}

func (s *session) start(ctx context.Context) error {
	roots := append([]string(nil), s.spec.ReadRoots...)
	if len(roots) == 0 {
		roots = []string{s.spec.Root}
	}
	options, err := watch.Pin(watch.Options{Roots: roots, IdentityRoots: []string{s.spec.Root}, Files: s.spec.ConfigurationFiles, ExcludedRoots: s.spec.ExcludedRoots, Filters: s.spec.Filters, FilterRoot: s.spec.Root, LinkRoot: s.spec.CheckoutRoot, MaxFiles: s.registry.limits.MaxFiles, MaxBytes: s.registry.limits.MaxInventoryBytes, MaxRegistrations: s.registry.limits.MaxRegistrations})
	if err != nil {
		return err
	}
	s.watchOptions = options
	// Arm the advisory source before the baseline scan. Events racing with the
	// scan may cause one redundant reconciliation, but cannot leave a later
	// change invisible. Unsupported platforms retain the bounded poll fallback.
	changeSource, changeErr := watch.NewChangeSource(ctx, options)
	if changeErr == nil {
		s.changeSource = changeSource
	}
	// A refused inventory, for example one above the file or byte limit,
	// answers the editor's initialize request below. A closed stream alone
	// would look like a crashed server.
	inventory, scanErr := watch.Scan(ctx, options)
	if scanErr == nil {
		s.refreshInputs = watch.NewCheckoutSnapshotObservation(options, inventory, s.recordInputScan)
		s.mu.Lock()
		s.inventory = inventory
		s.info.DiskSequence = 1
		s.mu.Unlock()
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := s.down.SetReadDeadline(deadline); err != nil {
			return errors.Join(scanErr, err)
		}
	}
	raw, err := lspwire.Read(s.reader)
	if err != nil {
		return errors.Join(scanErr, err)
	}
	message, err := parse(raw)
	if err != nil {
		return errors.Join(scanErr, err)
	}
	if message.Method != "initialize" || len(message.ID) == 0 {
		return errors.Join(scanErr, s.protocolFailure(errors.New("first LSP request must initialize")))
	}
	if scanErr != nil {
		return s.refuseInitialize(message.ID, scanErr)
	}
	if err := s.forwardInitialize(ctx, message); err != nil {
		return s.refuseInitialize(message.ID, err)
	}
	return nil
}

// forwardInitialize checks the editor's initialize request against the
// selected context, opens the native session, and sends the request to it.
func (s *session) forwardInitialize(ctx context.Context, message envelope) error {
	if err := s.prepareInitialize(&message); err != nil {
		if _, typed := errors.AsType[*contract.Error](err); !typed {
			// Untyped errors come from decoding the editor's parameters.
			err = s.protocolFailure(err)
		}
		return err
	}
	s.initID = message.key
	identity := s.identity()
	s.mu.Lock()
	inventory := s.inventory
	s.mu.Unlock()
	upstream, err := s.registry.backend.OpenEditor(ctx, supervisor.SessionSpec{Identity: identity, ShardKey: s.spec.ShardKey, Root: s.spec.Root, Roots: []string{s.spec.Root}, ReadRoots: s.spec.ReadRoots, ExcludedRoots: s.spec.ExcludedRoots, Filters: s.spec.Filters, ModuleRoots: s.spec.ModuleRoots, Environment: s.spec.Environment, LaunchEnvironment: s.spec.LaunchEnvironment, GoExecutable: s.spec.GoExecutable, Settings: s.spec.Configuration, Inventory: inventory, InventoryScope: s.watchOptions})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.upstream = upstream
	s.info.Identity = upstream.Identity()
	s.info.NativeSession = upstream.SessionID()
	s.pending[s.initID] = requestState{id: append(json.RawMessage(nil), message.ID...), method: "initialize"}
	s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return errors.Join(err, upstream.Close())
	}
	if err := s.prepareBuildInputs(&message); err != nil {
		return err
	}
	raw, err := marshalFrame(message)
	if err != nil {
		return err
	}
	raw, err = s.upstreamFrame(raw)
	if err != nil {
		return err
	}
	return s.writeUp(ctx, raw)
}

// refuseInitialize answers the editor's initialize request with the failure
// that ends the session and returns that failure. The client waits for this
// response; a stream that only closes looks like a crashed server. The write
// has its own bound because the startup deadline may already have expired.
// A session that is already closing is not answered.
func (s *session) refuseInitialize(id json.RawMessage, cause error) error {
	if s.ctx.Err() != nil {
		return cause
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.registry.limits.CloseTimeout)
	defer cancel()
	typed, ok := errors.AsType[*contract.Error](cause)
	if !ok {
		typed = fail(contract.CodeBackendFailure, s.identity(), cause)
	}
	raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": id, "error": typed.LSPError()})
	if err == nil {
		err = s.writeDown(ctx, raw)
	}
	if err != nil {
		return errors.Join(cause, err)
	}
	return cause
}
func (s *session) run(ctx, startup context.Context, initialized func()) error {
	s.workers.Go(func() { s.sendError(s.readUp()) })
	s.workers.Go(func() { s.sendError(s.readDown()) })
	s.workers.Go(func() { s.sendError(s.dispatch(startup)) })
	select {
	case <-s.ready:
		initialized()
	case err := <-s.errors:
		return normalize(err)
	case <-startup.Done():
		return startup.Err()
	case <-ctx.Done():
		select {
		case err := <-s.errors:
			return normalize(err)
		default:
			return normalize(ctx.Err())
		}
	}
	if err := s.down.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	s.workers.Go(func() { s.sendError(s.poll(ctx)) })
	select {
	case err := <-s.errors:
		return normalize(err)
	case <-ctx.Done():
		select {
		case err := <-s.errors:
			return normalize(err)
		default:
			return normalize(ctx.Err())
		}
	}
}

func (s *session) poll(ctx context.Context) error {
	if s.changeSource != nil {
		// Kernel queues are the immediate path. The ordinary bounded interval
		// remains as defense against platform omissions such as mmap writes.
		// Its expensive observation runs outside the semantic dispatch lane.
		reconcile := time.NewTicker(s.registry.limits.PollInterval)
		defer reconcile.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case _, ok := <-s.changeSource.Changes():
				if !ok {
					return s.pollInterval(ctx)
				}
				if batch := s.changeSource.Drain(); batch.First == 0 {
					continue
				}
				if err := s.pollOnce(ctx, changeRefresh); err != nil {
					return err
				}
			case <-reconcile.C:
				if s.resting(time.Now()) {
					continue
				}
				if err := s.pollOnce(ctx, periodicRefresh); err != nil {
					return err
				}
			}
		}
	}
	return s.pollInterval(ctx)
}

func (s *session) pollInterval(ctx context.Context) error {
	ticker := time.NewTicker(s.registry.limits.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if s.resting(time.Now()) {
				continue
			}
			if err := s.pollOnce(ctx, periodicRefresh); err != nil {
				return err
			}
		}
	}
}

// resting tells whether the periodic observation can wait because the editor
// has been silent for a while. Otherwise it records that one starts now.
func (s *session) resting(now time.Time) bool {
	if s.buildInputs == nil {
		return false // The requests to a separate gopls do not check the files.
	}
	interval := s.registry.limits.PollInterval
	s.mu.Lock()
	pause := watch.IdlePause(now.Sub(s.used), interval)
	s.mu.Unlock()
	if pause > interval && now.Sub(s.observed) < pause {
		return true
	}
	s.observed = now
	return false
}

func (s *session) pollOnce(ctx context.Context, trigger refreshTrigger) error {
	call, cancel := context.WithTimeout(ctx, s.registry.limits.RequestTimeout)
	defer cancel()
	return s.pollRefresh(call, func(ctx context.Context) (refreshObservation, error) {
		return s.observeRefresh(ctx, trigger)
	})
}

const (
	refreshStageObserve = "worktree_observation"
	refreshStageLane    = "editor_lane"
	refreshStageCommit  = "refresh_commit"
	refreshStageNotify  = "native_notification"
	refreshStageFence   = "native_fence"
	refreshStageVerify  = "final_observation"

	reconciliationLogThreshold = time.Second
)

type refreshTrace struct {
	started      time.Time
	stage        string
	observation  time.Duration
	laneWait     time.Duration
	notification time.Duration
	fence        time.Duration
	verification time.Duration
	events       int
	files        int
	bytes        int64
	hashedBytes  int64
	reusedBytes  int64
}

func (t *refreshTrace) begin(stage string) func() {
	if t == nil {
		return func() {}
	}
	t.stage = stage
	started := time.Now()
	return func() {
		elapsed := time.Since(started)
		switch stage {
		case refreshStageObserve:
			t.observation += elapsed
		case refreshStageLane:
			t.laneWait += elapsed
		case refreshStageNotify:
			t.notification += elapsed
		case refreshStageFence:
			t.fence += elapsed
		case refreshStageVerify:
			t.verification += elapsed
		}
	}
}

func (t *refreshTrace) snapshot(snapshot watch.Snapshot) {
	if t == nil {
		return
	}
	t.files = len(snapshot.Entries)
	t.bytes = snapshot.Bytes
	t.hashedBytes = snapshot.HashedBytes
	t.reusedBytes = snapshot.ReusedBytes
}

func (t *refreshTrace) dominantStage() string {
	stages := []struct {
		name    string
		elapsed time.Duration
	}{
		{refreshStageObserve, t.observation},
		{refreshStageLane, t.laneWait},
		{refreshStageNotify, t.notification},
		{refreshStageFence, t.fence},
		{refreshStageVerify, t.verification},
	}
	dominant := stages[0]
	for _, candidate := range stages[1:] {
		if candidate.elapsed > dominant.elapsed {
			dominant = candidate
		}
	}
	return dominant.name
}

func (s *session) logRefresh(message string, trace *refreshTrace, warn bool) {
	if s.registry.logger == nil {
		return
	}
	identity := s.identity()
	fields := []any{
		"contextId", identity.ContextID,
		"generation", identity.Generation,
		"stage", trace.stage,
		"dominantStage", trace.dominantStage(),
		"elapsedMillis", time.Since(trace.started).Milliseconds(),
		"observationMillis", trace.observation.Milliseconds(),
		"laneWaitMillis", trace.laneWait.Milliseconds(),
		"notificationMillis", trace.notification.Milliseconds(),
		"fenceMillis", trace.fence.Milliseconds(),
		"verificationMillis", trace.verification.Milliseconds(),
		"events", trace.events,
		"files", trace.files,
		"bytes", trace.bytes,
		"hashedBytes", trace.hashedBytes,
		"reusedBytes", trace.reusedBytes,
	}
	if warn {
		fields = append(fields, "timeoutMillis", s.registry.limits.RequestTimeout.Milliseconds())
		s.registry.logger.Warn(message, fields...)
		return
	}
	s.registry.logger.Info(message, fields...)
}

func (s *session) pollRefresh(ctx context.Context, observe func(context.Context) (refreshObservation, error)) error {
	trace := &refreshTrace{started: time.Now(), stage: refreshStageObserve}
	finished := trace.begin(refreshStageObserve)
	observation, err := observe(ctx)
	finished()
	trace.snapshot(observation.snapshot)
	if err == nil {
		finished = trace.begin(refreshStageLane)
		err = s.lock(ctx)
		finished()
		if err == nil {
			trace.stage = refreshStageCommit
			err = s.commitRefreshTraced(ctx, observation, trace)
			s.unlock()
		}
	}
	if err == nil {
		trace.stage = "complete"
		// Successful ordinary saves are expected and would make the service log
		// scale with editor activity. Preserve stage evidence only for a slow
		// success; every timeout remains a warning below.
		if trace.events > 0 && time.Since(trace.started) >= reconciliationLogThreshold {
			s.logRefresh("editor_reconciliation", trace, false)
		}
		return nil
	}
	// Filesystem events and the bounded poll only schedule eager reconciliation.
	// A slow observation must not terminate the editor session: the next event
	// or poll retries it, while semantic requests retain their own freshness
	// checks. Preserve cancellation of the session lifetime itself.
	if errors.Is(err, context.DeadlineExceeded) && s.ctx.Err() == nil {
		s.logRefresh("editor_reconciliation_timeout", trace, true)
		return nil
	}
	var failure *contract.Error
	if errors.As(err, &failure) && failure.Data().Code == contract.CodeNotReady {
		// An interrupted observation is retried by a queued OS signal or the
		// polling interval. The session still owns the unsaved buffers.
		return nil
	}
	return err
}
func normalize(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
func (s *session) lock(ctx context.Context) error {
	select {
	case s.op <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.failure(contract.CodeStaleGeneration, nil)
	}
}
func (s *session) unlock() { <-s.op }
func (s *session) write(ctx context.Context, conn net.Conn, gate chan struct{}, raw []byte) error {
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return s.failure(contract.CodeStaleGeneration, nil)
	}
	return lspwire.Write(ctx, conn, raw)
}
func (s *session) writeUp(ctx context.Context, raw []byte) error {
	return s.write(ctx, s.upstream.Connection(), s.upWrite, raw)
}
func (s *session) writeDown(ctx context.Context, raw []byte) error {
	return s.write(ctx, s.down, s.downWrite, raw)
}
func (s *session) notify(ctx context.Context, method string, params any) error {
	raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return err
	}
	return s.writeUp(ctx, raw)
}
func (s *session) call(ctx context.Context, method string, params any) (envelope, error) {
	s.mu.Lock()
	s.next++
	id := s.info.Handle + ":" + strconv.FormatUint(s.next, 10)
	response := make(chan envelope, 1)
	s.internal["s:"+id] = response
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.internal, "s:"+id); s.mu.Unlock() }()
	raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return envelope{}, err
	}
	if err = s.writeUp(ctx, raw); err != nil {
		return envelope{}, err
	}
	select {
	case reply := <-response:
		if len(reply.Error) != 0 {
			return reply, s.failure(contract.CodeBackendFailure, errors.New("native synchronization failed"))
		}
		return reply, nil
	case <-ctx.Done():
		return envelope{}, ctx.Err()
	case <-s.ctx.Done():
		return envelope{}, s.failure(contract.CodeStaleGeneration, nil)
	}
}
func (s *session) fence(ctx context.Context) error {
	result, err := s.call(ctx, "gopls/sessions", nil)
	if err != nil {
		return err
	}
	var state struct {
		Current string `json:"currentClientID"`
	}
	if json.Unmarshal(result.Result, &state) != nil || state.Current != s.upstream.SessionID() {
		return s.failure(contract.CodeStaleGeneration, nil)
	}
	return nil
}
func (s *session) readDown() error {
	for {
		raw, err := lspwire.Read(s.reader)
		if err != nil {
			return err
		}
		message, err := parse(raw)
		if err != nil {
			return err
		}
		if !validClientKind(message) {
			return s.protocolFailure(errors.New("LSP request/notification kind does not match method"))
		}
		s.mu.Lock()
		s.used = time.Now()
		s.mu.Unlock()
		if message.Method == "" {
			s.mu.Lock()
			callback, ok := s.callbacks[message.key]
			delete(s.callbacks, message.key)
			s.mu.Unlock()
			if !ok {
				return s.protocolFailure(errors.New("response does not belong to this editor"))
			}
			if callback.method == "workspace/configuration" && len(message.Error) == 0 {
				if err := s.prepareConfiguration(&message); err != nil {
					return err
				}
				raw, err = marshalFrame(message)
				if err != nil {
					return err
				}
			}
			if !bytes.Equal(message.ID, callback.id) {
				message.ID = callback.id
				raw, err = marshalFrame(message)
				if err != nil {
					return err
				}
			}
			if callback.method == "workspace/workspaceFolders" && len(message.Error) == 0 {
				raw, err = s.upstreamFrame(raw)
				if err != nil {
					return err
				}
			}
			if err := s.writeUp(s.ctx, raw); err != nil {
				return err
			}
			continue
		}
		var id string
		if len(message.ID) > 0 && message.ID[0] == '"' {
			if err := json.Unmarshal(message.ID, &id); err != nil {
				return err
			}
		}
		if strings.HasPrefix(id, s.info.Handle+":") || strings.HasPrefix(message.Method, "gopls/") {
			return s.failure(contract.CodePermissionDenied, nil)
		}
		if message.Method == "$/cancelRequest" {
			var params struct {
				ID json.RawMessage `json:"id"`
			}
			if err := json.Unmarshal(message.Params, &params); err != nil {
				return err
			}
			key, err := idKey(params.ID)
			if err != nil {
				return err
			}
			s.mu.Lock()
			_, queued := s.queuedIDs[key]
			if queued {
				s.queuedIDs[key] = true
			}
			_, sent := s.pending[key]
			s.mu.Unlock()
			if sent {
				if err := s.writeUp(s.ctx, raw); err != nil {
					return err
				}
			}
			continue
		}
		if len(message.ID) > 0 {
			admitted, err := s.admitRequest(message)
			if err != nil {
				return err
			}
			if !admitted {
				continue
			}
		}
		// The editor waits for a reply from here on, so the time that the
		// frame then spends waiting for queue space counts too.
		if err := s.enqueue(queuedFrame{raw: raw, arrived: time.Now()}); err != nil {
			return err
		}
	}
}

// admitRequest registers a request from the editor before it is queued. A
// request beyond the pending limit gets a retryable overloaded reply, and the
// session continues. A second request with an active ID violates the
// protocol and ends the session.
func (s *session) admitRequest(message envelope) (bool, error) {
	s.mu.Lock()
	_, queued := s.queuedIDs[message.key]
	_, sent := s.pending[message.key]
	full := len(s.queuedIDs)+len(s.pending) >= s.registry.limits.MaxPending
	admitted := !queued && !sent && !full
	if admitted {
		s.queuedIDs[message.key] = false
	}
	s.mu.Unlock()
	switch {
	case queued || sent:
		return false, s.protocolFailure(errors.New("duplicate active LSP request ID"))
	case full:
		raw, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": fail(contract.CodeOverloaded, s.identity(), nil).LSPError()})
		if err != nil {
			return false, err
		}
		return false, s.writeDown(s.ctx, raw)
	}
	return true, nil
}

// enqueue appends a frame to the queue in arrival order. While the queue
// holds MaxQueuedBytes, the reader waits here and does not read from the
// editor, so the socket slows the editor down. Notifications get no reply
// and cannot be refused; waiting is the only way to bound them. The wait
// holds no lock that dispatch needs, and it ends with the session. A frame
// always fits an empty queue.
//
// The budget counts bytes, not frames. While the reader waits, an editor's
// answer to a native request stays behind the frames it sent earlier, and
// gopls can wait for such an answer before it finishes a notification: with
// verboseWorkDoneProgress it asks for a progress token inside every
// didOpen and didChange. A limit of a few hundred small frames would stop
// the reader in front of that answer.
func (s *session) enqueue(frame queuedFrame) error {
	charge := frame.charge()
	for {
		s.mu.Lock()
		fits := len(s.queue) == 0 || s.queuedBytes+charge <= s.registry.limits.MaxQueuedBytes
		if fits {
			s.queue = append(s.queue, frame)
			s.queuedBytes += charge
		}
		s.mu.Unlock()
		if fits {
			wake(s.queueReady)
			return nil
		}
		select {
		case <-s.queueSpace:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
}

// dequeue removes the oldest frame, waiting for one if the queue is empty.
func (s *session) dequeue() (queuedFrame, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			return queuedFrame{}, err
		}
		s.mu.Lock()
		if len(s.queue) > 0 {
			frame := s.queue[0]
			s.queue[0] = queuedFrame{}
			s.queue = s.queue[1:]
			if len(s.queue) == 0 {
				s.queue = nil // release the array that a burst grew
			}
			s.queuedBytes -= frame.charge()
			s.mu.Unlock()
			wake(s.queueSpace)
			return frame, nil
		}
		s.mu.Unlock()
		select {
		case <-s.queueReady:
		case <-s.ctx.Done():
		}
	}
}

// wake leaves a wakeup for the single goroutine that waits on signal. One
// pending wakeup is enough, because the waiter checks the queue after each.
func wake(signal chan struct{}) {
	select {
	case signal <- struct{}{}:
	default:
	}
}

func (s *session) dispatch(startup context.Context) error {
	for {
		queued, err := s.dequeue()
		if err != nil {
			return err
		}
		if queued.message, err = parse(queued.raw); err != nil {
			return err
		}
		// The initialized notification ends startup only after gopls
		// answers the session fence. A cold workspace can take longer
		// than a request, but it gets no new initialization window.
		if queued.message.Method == "initialized" {
			if err := s.dispatchOne(startup, queued); err != nil {
				return err
			}
			continue
		}
		// The editor waits for a request's reply from the moment it sent the
		// request, so the request's deadline runs from its arrival. Nobody
		// waits for a notification, and a long backlog of them is not a
		// stuck native session: its deadline bounds only its own dispatch.
		start := queued.arrived
		if len(queued.message.ID) == 0 {
			start = time.Now()
		}
		ctx, cancel := context.WithDeadline(s.ctx, start.Add(s.registry.limits.RequestTimeout))
		err = s.dispatchOne(ctx, queued)
		cancel()
		if err != nil {
			return err
		}
	}
}
func (s *session) dispatchOne(ctx context.Context, q queuedFrame) error {
	message := q.message
	if !validClientKind(message) {
		return s.protocolFailure(errors.New("LSP request/notification kind does not match method"))
	}
	// Responses and cancellations bypass the semantic lane so a blocked native
	// request cannot prevent the editor from answering its callback or cancelling.
	if message.Method == "$/cancelRequest" {
		return s.writeUp(ctx, q.raw)
	}
	if message.Method == "exit" {
		s.mu.Lock()
		safe := s.shutdown
		s.mu.Unlock()
		if safe {
			if err := s.writeUp(ctx, q.raw); err != nil {
				return err
			}
		}
		return io.EOF
	}
	// A request whose deadline passes before it reaches the native session
	// gets a timeout reply. The session goes on with the frames behind it.
	if len(message.ID) > 0 && ctx.Err() != nil {
		return s.refuseQueuedRequest(message, ctx.Err())
	}
	if err := s.lock(ctx); err != nil {
		if len(message.ID) > 0 && ctx.Err() != nil && s.ctx.Err() == nil {
			return s.refuseQueuedRequest(message, ctx.Err())
		}
		return err
	}
	defer s.unlock()
	s.mu.Lock()
	state := s.info.State
	initResult := append(json.RawMessage(nil), s.initResult...)
	s.mu.Unlock()
	if message.Method == "initialized" {
		if state != "initializing" || len(initResult) == 0 {
			return s.protocolFailure(nil)
		}
		if err := s.writeUp(ctx, q.raw); err != nil {
			return err
		}
		if err := s.fence(ctx); err != nil {
			return err
		}
		if err := s.upstream.Initialized(ctx, initResult); err != nil {
			return err
		}
		s.mu.Lock()
		s.info.State = "ready"
		s.mu.Unlock()
		s.readyOnce.Do(func() {
			close(s.ready)
			if s.registry.ready != nil {
				s.registry.ready(s.spec.ProjectID)
			}
		})
		return nil
	}
	if state != "ready" {
		return s.failure(contract.CodeNotReady, nil)
	}
	if !commandAllowed(message) {
		return s.refuseCommand(ctx, message)
	}
	if message.Method == "initialize" || message.Method == "workspace/didChangeWorkspaceFolders" {
		return s.failure(contract.CodeConflict, nil)
	}
	if message.Method == "workspace/didChangeConfiguration" {
		if err := s.prepareSettingsNotification(&message); err != nil {
			return err
		}
		raw, err := marshalFrame(message)
		if err != nil {
			return err
		}
		q.raw = raw
	}
	mutation := strings.HasPrefix(message.Method, "textDocument/did")
	var next map[string]editguard.Document
	if mutation {
		var err error
		next, err = s.updatedDocuments(message)
		if err != nil {
			return err
		}
	}
	var routingErr error
	q.raw, routingErr = s.upstreamFrame(q.raw)
	if routingErr != nil {
		return routingErr
	}
	if len(message.ID) > 0 {
		request := requestState{method: message.Method, editKind: resultEditKind(message)}
		if s.buildInputs != nil && message.Method != "shutdown" {
			if err := s.refresh(ctx); err != nil {
				return s.refuseQueuedRequest(message, err)
			}
			request.buildRev, _ = s.buildRevision()
		}
		if request.editKind != "" {
			s.mu.Lock()
			request.documents = cloneDocuments(s.documents)
			request.inventory = s.inventory
			s.mu.Unlock()
		}
		if err := s.forwardRequest(ctx, message, q.raw, request); err != nil {
			return err
		}
	} else if err := s.writeUp(ctx, q.raw); err != nil {
		return err
	}
	if len(message.ID) == 0 {
		if err := s.fence(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		if mutation {
			s.documents = next
			s.info.DocumentSequence++
			s.replaceDeliveryLocked()
		}
		s.mu.Unlock()
	}
	return nil
}

// refuseQueuedRequest answers a request that cannot reach the native session:
// its build-input refresh failed or its deadline passed. The editor's
// connection and unsaved buffers stay available for later requests.
func (s *session) refuseQueuedRequest(message envelope, cause error) error {
	s.mu.Lock()
	delete(s.queuedIDs, message.key)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, s.registry.limits.CloseTimeout)
	defer cancel()
	err := fail(contract.CodeNotReady, s.identity(), cause)
	raw, marshalErr := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": err.LSPError()})
	if marshalErr != nil {
		return marshalErr
	}
	return s.writeDown(ctx, raw)
}

// forwardRequest orders admission and a later cancellation with the actual
// frame write. A queued cancellation produces one terminal response without
// forwarding a request that the native server has never observed. So does a
// deadline that passes while another write, such as the editor's answer to a
// callback, holds the gate. A deadline during the write itself ends the
// session, because the native server may have received part of the frame.
func (s *session) forwardRequest(ctx context.Context, message envelope, raw []byte, request requestState) error {
	select {
	case s.upWrite <- struct{}{}:
		defer func() { <-s.upWrite }()
	case <-ctx.Done():
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return s.refuseQueuedRequest(message, err)
	}
	id := message.ID
	s.mu.Lock()
	cancelled := s.queuedIDs[message.key]
	delete(s.queuedIDs, message.key)
	if !cancelled {
		request.id = append(json.RawMessage(nil), id...)
		s.pending[message.key] = request
	}
	s.mu.Unlock()
	if cancelled {
		response, err := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32800, "message": "request cancelled before native dispatch"}})
		if err != nil {
			return err
		}
		return s.writeDown(ctx, response)
	}
	return lspwire.Write(ctx, s.upstream.Connection(), raw)
}

func (s *session) readUp() error {
	for _, raw := range s.upstream.Initial() {
		if err := s.writeDown(s.ctx, raw); err != nil {
			return err
		}
	}
	for {
		raw, err := lspwire.Read(s.upstream.Reader())
		if err != nil {
			return err
		}
		message, err := parse(raw)
		if err != nil {
			return err
		}
		if message.Method == "" {
			s.mu.Lock()
			internal := s.internal[message.key]
			request, found := s.pending[message.key]
			if internal == nil {
				delete(s.pending, message.key)
			}
			s.mu.Unlock()
			if internal != nil {
				select {
				case internal <- message:
				default:
					return s.failure(contract.CodeBackendFailure, errors.New("duplicate native response"))
				}
				continue
			}
			var id string
			if len(message.ID) > 0 && message.ID[0] == '"' {
				if err := json.Unmarshal(message.ID, &id); err != nil {
					return err
				}
			}
			if strings.HasPrefix(id, s.info.Handle+":") {
				continue
			} // Late internal deadline reply.
			if !found {
				return s.failure(contract.CodeBackendFailure, errors.New("foreign native response"))
			}
			if !bytes.Equal(message.ID, request.id) {
				message.ID = request.id
				raw, err = marshalFrame(message)
				if err != nil {
					return err
				}
			}
			if request.method == "initialize" {
				if len(message.Error) > 0 {
					return s.writeDown(s.ctx, raw)
				}
				var initialized struct {
					Capabilities struct {
						PositionEncoding string `json:"positionEncoding"`
					} `json:"capabilities"`
				}
				if json.Unmarshal(message.Result, &initialized) != nil || initialized.Capabilities.PositionEncoding != "" && initialized.Capabilities.PositionEncoding != "utf-16" {
					return s.refuseInitialize(request.id, s.failure(contract.CodeUnsupportedBackend, nil))
				}
				message.Result, err = filterCommands(message.Result)
				if err != nil {
					return s.refuseInitialize(request.id, err)
				}
				raw, err = marshalFrame(message)
				if err != nil {
					return err
				}
				s.mu.Lock()
				s.initResult = append(json.RawMessage(nil), message.Result...)
				s.mu.Unlock()
			}
			if request.method == "shutdown" && len(message.Error) == 0 {
				s.mu.Lock()
				s.shutdown = true
				// Retire MCP clients before acknowledging shutdown. The LSP
				// transport remains open to forward the editor's exit.
				s.info.State = "closing"
				for binding := range s.bindings {
					binding.cancel()
				}
				s.mu.Unlock()
			}
			if request.buildRev != 0 && len(message.Error) == 0 {
				ctx, cancel := context.WithTimeout(s.ctx, s.registry.limits.RequestTimeout)
				err := s.checkBuildReply(ctx, request.buildRev)
				cancel()
				if err != nil {
					message.Result = nil
					message.Error, err = json.Marshal(fail(contract.CodeNotReady, s.identity(), err).LSPError())
					if err != nil {
						return err
					}
					raw, err = marshalFrame(message)
					if err != nil {
						return err
					}
				}
			}
			if request.editKind != "" && len(message.Error) == 0 && !bytes.Equal(message.Result, []byte("null")) {
				if err := s.validateResultEdits(request, message.Result); err != nil {
					message.Result = nil
					message.Error = json.RawMessage(`{"code":-32603,"message":"edit proposal failed workspace/version validation"}`)
					raw, err = marshalFrame(message)
					if err != nil {
						return err
					}
				}
			}
		} else if len(message.ID) > 0 {
			if handled, err := s.respondBuildConfiguration(message); handled || err != nil {
				if err != nil {
					return err
				}
				continue
			}
			s.mu.Lock()
			_, duplicate := s.callbacks[message.key]
			if duplicate || len(s.callbacks) >= s.registry.limits.MaxPending {
				s.mu.Unlock()
				return s.failure(contract.CodeOverloaded, nil)
			}
			s.callbacks[message.key] = callbackState{method: message.Method, id: append(json.RawMessage(nil), message.ID...)}
			s.mu.Unlock()
			if message.Method == "workspace/applyEdit" {
				if err := s.validateApply(message.Params); err != nil {
					response, marshalErr := marshalFrame(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": map[string]any{"applied": false, "failureReason": "edit failed workspace/version validation"}})
					if marshalErr != nil {
						return marshalErr
					}
					s.mu.Lock()
					delete(s.callbacks, message.key)
					s.mu.Unlock()
					if err := s.writeUp(s.ctx, response); err != nil {
						return err
					}
					continue
				}
			}
		}
		if message.Method == "textDocument/publishDiagnostics" {
			if _, ready := s.buildRevision(); !ready {
				continue
			}
		}
		raw, err = s.downstreamFrame(raw)
		if err != nil {
			return err
		}
		if err := s.writeDown(s.ctx, raw); err != nil {
			return err
		}
	}
}
func (s *session) replaceDeliveryLocked() {
	s.deliveryCancel()
	s.deliveryEpoch, s.deliveryCancel = context.WithCancel(s.ctx)
}
