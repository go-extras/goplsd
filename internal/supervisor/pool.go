// Package supervisor owns backend processes and their private transports.
// Process handles and an inherited lifetime pipe establish ownership. Persisted
// PIDs are never adopted, attached to, signalled, or treated as authority.
package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	startupTimeout = 45 * time.Second
	stopTimeout    = 5 * time.Second
	// exitTimeout is the part of stopTimeout that keeper shutdown cannot use:
	// the backend always gets at least this long to exit after lifetime EOF.
	exitTimeout = time.Second
)

type Options struct {
	RuntimeDir          string
	Executable          string
	Manifest            string
	MaxBackends         int
	IdleTTL             time.Duration
	MaxSessionsPerShard int

	// started receives the ID of a backend process before it is ready.
	started func(pid int)
}

// SessionSpec is a snapshot of the resolved context and effective profile.
// Roots are LSP workspace roots; ReadRoots include local module replacements.
type SessionSpec struct {
	Identity          contract.Identity
	ShardKey          string
	Root              string
	Roots             []string
	ReadRoots         []string
	ExcludedRoots     []string
	Filters           []string
	ModuleRoots       []string
	Environment       []string
	LaunchEnvironment []string
	GoExecutable      string
	Settings          map[string]any
	Watcher           keeper.Watcher
	// Inventory describes the files in InventoryScope before the session
	// starts, if the caller has scanned them.
	Inventory      watch.Snapshot
	InventoryScope watch.Options
}

type Pool struct {
	options            Options
	lock               *localipc.LockFile
	ctx                context.Context
	cancel             context.CancelFunc
	mu                 sync.Mutex
	entries            map[string]*entry
	closed             bool
	upgrading          bool
	preparing          bool
	prepared           *Candidate
	executable         *backend.Executable
	identity           string
	nextEpoch          uint64
	wg                 sync.WaitGroup
	closeOnce          sync.Once
	closedDone         chan struct{}
	closeErr           error
	ownedCandidate     *Candidate
	candidates         map[*Candidate]struct{}
	cleanupErr         error
	launchBackend      func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error)
	removeCandidateDir func(string) error
}

type entry struct {
	ready   chan struct{}
	process *process
	// startingPID and epoch name the process before the field above does.
	startingPID int
	epoch       uint64
	err         error
	draining    bool
	drained     chan struct{}
	drainErr    error
}

type process struct {
	cmd      *exec.Cmd
	adapter  *backend.Adapter
	epoch    uint64
	dir      string
	socket   string
	owner    *os.File
	done     chan struct{}
	mu       sync.Mutex
	err      error
	sessions map[*Session]struct{}
	editors  map[*EditorSession]struct{}
	closing  bool
	stopOnce sync.Once
	stopped  chan struct{}
	stopErr  error
	pending  int
	uses     int
	idleAt   time.Time
	initial  net.Conn // authenticated listener readiness; consumed by first session
}

type BackendStatus struct {
	ShardKey string `json:"shardKey"`
	Epoch    uint64 `json:"epoch"`
	State    string `json:"state"`
	Sessions int    `json:"sessions"`
}

func New(options Options) (*Pool, error) {
	if options.IdleTTL == 0 {
		options.IdleTTL = 5 * time.Minute
	}
	if options.MaxSessionsPerShard == 0 {
		options.MaxSessionsPerShard = 100
	}
	if options.MaxBackends <= 0 || options.MaxBackends > 64 || !filepath.IsAbs(options.Executable) || !filepath.IsAbs(options.Manifest) {
		return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if options.IdleTTL < 0 || options.MaxSessionsPerShard < 1 || options.MaxSessionsPerShard > 65536 {
		return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	if err := CheckRuntimeDir(options.RuntimeDir); err != nil {
		return nil, err
	}
	if err := localipc.Prepare(options.RuntimeDir); err != nil {
		return nil, err
	}
	lock, err := localipc.Lock(options.RuntimeDir, "backends.lock")
	if err != nil {
		return nil, err
	}
	qualification, cancelQualification := context.WithTimeout(context.Background(), startupTimeout)
	defer cancelQualification()
	executable, err := backend.InspectManagedExecutable(qualification, options.Executable, options.Manifest, []string{"GOTELEMETRY=off"})
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	epoch, _, err := randomMaterial()
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if err := removeStaleRuntime(options); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{options: options, lock: lock, ctx: ctx, cancel: cancel, entries: make(map[string]*entry), closedDone: make(chan struct{}), executable: executable, identity: backend.PrivateVariant + ":" + executable.SHA256(), nextEpoch: epoch, launchBackend: launch, removeCandidateDir: os.RemoveAll}
	p.wg.Add(1)
	go p.maintainSessions()
	return p, nil
}

// Identity changes only after an explicitly qualified upgrade is published.
func (p *Pool) Identity() string { p.mu.Lock(); defer p.mu.Unlock(); return p.identity }

const (
	// maxSocketPath is the longest backend socket pathname accepted on every
	// platform: portable sockaddr limits are smaller than filesystem paths.
	maxSocketPath = 100
	epochPrefix   = "epoch-"
	socketName    = "lsp.sock"
)

// CheckRuntimeDir refuses a runtime directory in which a backend socket
// could exceed the pathname socket limit. A caller checks it before serving,
// so a long directory fails at startup instead of on the first attachment.
func CheckRuntimeDir(dir string) error {
	dir = filepath.Clean(dir)
	longest := filepath.Join(dir, epochPrefix+strings.Repeat("x", localipc.TempDirSuffixMax), socketName)
	if len(longest) > maxSocketPath {
		return contract.NewRuntimeDirectoryError(contract.Identity{}, maxSocketPath-(len(longest)-len(dir)))
	}
	return nil
}

func failure(code contract.Code, identity contract.Identity, err error) error {
	return contract.NewError(code, identity, err)
}

func cloneSpec(spec SessionSpec) (SessionSpec, error) {
	if spec.ShardKey == "" || len(spec.ShardKey) > 256 || spec.Identity.ContextID == "" || spec.Identity.Generation == 0 || !filepath.IsAbs(spec.Root) {
		return SessionSpec{}, failure(contract.CodeInvalidConfiguration, spec.Identity, nil)
	}
	spec.Roots = append([]string(nil), spec.Roots...)
	spec.ReadRoots = append([]string(nil), spec.ReadRoots...)
	spec.ModuleRoots = append([]string(nil), spec.ModuleRoots...)
	spec.Environment = append([]string(nil), spec.Environment...)
	spec.LaunchEnvironment = append([]string(nil), spec.LaunchEnvironment...)
	raw, err := json.Marshal(spec.Settings)
	if err != nil || len(raw) > 1<<20 {
		return SessionSpec{}, failure(contract.CodeInvalidConfiguration, spec.Identity, err)
	}
	if spec.Settings != nil {
		var settings map[string]any
		if err := json.Unmarshal(raw, &settings); err != nil {
			return SessionSpec{}, err
		}
		spec.Settings = settings
	}
	return spec, nil
}

// Open deduplicates backend creation by compatible shard, then creates an
// independently initialized keeper. Cancelling one waiter never cancels another
// waiter's shared process startup. Pool.Close owns cancellation of that work.
func (p *Pool) Open(ctx context.Context, spec SessionSpec) (*Session, error) {
	spec, err := cloneSpec(spec)
	if err != nil {
		return nil, err
	}
	proc, release, err := p.reserveProcess(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer release()
	return proc.open(ctx, spec)
}

func (p *Pool) acquireProcess(ctx context.Context, spec SessionSpec) (*process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, failure(contract.CodeBackendFailure, spec.Identity, nil)
	}
	if p.upgrading {
		p.mu.Unlock()
		return nil, failure(contract.CodeNotReady, spec.Identity, nil)
	}
	p.reclaimExitedLocked()
	e := p.entries[spec.ShardKey]
	if e != nil && e.draining {
		p.mu.Unlock()
		return nil, failure(contract.CodeNotReady, spec.Identity, nil)
	}
	if e == nil {
		if len(p.entries) >= p.options.MaxBackends {
			p.mu.Unlock()
			return nil, failure(contract.CodeResourceExhausted, spec.Identity, nil)
		}
		if p.nextEpoch == ^uint64(0) {
			p.mu.Unlock()
			return nil, failure(contract.CodeResourceExhausted, spec.Identity, nil)
		}
		p.nextEpoch++
		e = &entry{ready: make(chan struct{})}
		p.entries[spec.ShardKey] = e
		p.wg.Add(1)
		go p.start(spec, e, p.options, p.executable, p.nextEpoch)
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.ctx.Done():
		return nil, failure(contract.CodeBackendFailure, spec.Identity, nil)
	case <-e.ready:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.process, nil
}

func (p *Pool) start(spec SessionSpec, e *entry, options Options, executable *backend.Executable, epoch uint64) {
	defer p.wg.Done()
	ctx, cancel := context.WithTimeout(p.ctx, startupTimeout)
	defer cancel()
	options.started = func(pid int) {
		p.mu.Lock()
		defer p.mu.Unlock()
		e.startingPID, e.epoch = pid, epoch
	}
	process, err := p.launchBackend(ctx, options, spec, executable, epoch)
	p.mu.Lock()
	e.process, e.err = process, err
	if err != nil && process == nil && p.entries[spec.ShardKey] == e {
		delete(p.entries, spec.ShardKey)
	}
	if process != nil {
		process.mu.Lock()
		process.markIdleLocked(time.Now())
		process.mu.Unlock()
		p.wg.Add(1)
		go p.reap(spec.ShardKey, e, process)
	}
	close(e.ready)
	p.mu.Unlock()
}

// Only process completion releases a slot, including failed startup and drain.
func (p *Pool) reap(shard string, e *entry, process *process) {
	defer p.wg.Done()
	<-process.done
	p.mu.Lock()
	if p.entries[shard] == e {
		delete(p.entries, shard)
	}
	p.mu.Unlock()
}

func (p *Pool) reclaimExitedLocked() {
	for shard, e := range p.entries {
		if e.process != nil && channelClosed(e.process.done) {
			delete(p.entries, shard)
		}
	}
}

func randomMaterial() (uint64, string, error) {
	var value [40]byte
	if _, err := rand.Read(value[:]); err != nil {
		return 0, "", err
	}
	epoch := binary.BigEndian.Uint64(value[:8])
	if epoch == 0 {
		epoch = 1
	}
	return epoch, hex.EncodeToString(value[8:]), nil
}

func launch(ctx context.Context, options Options, spec SessionSpec, executable *backend.Executable, epoch uint64) (proc *process, resultErr error) {
	if err := executable.Verify(ctx, options.Executable); err != nil {
		return nil, err
	}
	_, token, err := randomMaterial()
	if err != nil {
		return nil, err
	}
	dir, err := localipc.TempDir(options.RuntimeDir, epochPrefix)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil && proc == nil {
			resultErr = errors.Join(resultErr, os.RemoveAll(dir))
		}
	}()
	if err := localipc.Prepare(dir); err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, socketName)
	// New already applied CheckRuntimeDir; this keeps the limit if TempDir's
	// names ever grow.
	if len(socket) > maxSocketPath {
		return nil, contract.NewRuntimeDirectoryError(spec.Identity, maxSocketPath-(len(socket)-len(options.RuntimeDir)))
	}
	tokenFile := filepath.Join(dir, "credential")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		return nil, err
	}
	if err := localipc.SecureFile(tokenFile); err != nil {
		return nil, err
	}
	adapter, err := backend.NewPrivate(epoch, executable, token)
	if err != nil {
		return nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, closeFile(reader))
		if resultErr != nil {
			resultErr = errors.Join(resultErr, closeFile(writer))
		}
	}()
	// #nosec G204 -- Only the explicitly qualified, byte-verified executable is launched; arguments are fixed and never interpreted by a shell.
	cmd := exec.Command(executable.Path(), "serve", "-listen=unix;"+socket, "-mcp.listen=127.0.0.1:0", "-listen.timeout=0")
	cmd.Dir = spec.Root
	launchEnvironment := spec.LaunchEnvironment
	if len(launchEnvironment) == 0 {
		launchEnvironment = spec.Environment
	}
	ownerHandle, err := configureOwnerPipe(cmd, reader)
	if err != nil {
		return nil, err
	}
	cmd.Env = privateEnvironment(launchEnvironment, tokenFile, ownerHandle)
	cmd.Stdout, cmd.Stderr = adapter.StartupLog(), adapter.StartupLog()
	if err := executable.Verify(ctx, executable.Path()); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, failure(contract.CodeBackendFailure, spec.Identity, err)
	}
	if options.started != nil {
		options.started(cmd.Process.Pid)
	}
	resultErr = errors.Join(resultErr, closeFile(reader))
	proc = &process{cmd: cmd, adapter: adapter, epoch: epoch, dir: dir, socket: socket, owner: writer, done: make(chan struct{}), sessions: make(map[*Session]struct{}), editors: make(map[*EditorSession]struct{}), stopped: make(chan struct{})}
	go proc.wait()
	defer func() {
		if resultErr != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout+time.Second)
			defer cancel()
			resultErr = errors.Join(resultErr, proc.stop(cleanup))
		}
	}()
	if err := adapter.ProcessStarted(); err != nil {
		return proc, err
	}
	if _, err := adapter.Discovery().Endpoints(ctx); err != nil {
		return proc, err
	}
	// The raw socket is private by parent directory from its first instant.
	// Tighten the inode mode before any connection is admitted by our adapter.
	for {
		if _, err := os.Lstat(socket); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return proc, err
		}
		select {
		case <-ctx.Done():
			return proc, ctx.Err()
		case <-proc.done:
			return proc, proc.errValue()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := localipc.SecureSocket(socket); err != nil {
		return proc, err
	}
	// bind creates the socket inode before listen makes it connectable. Retain
	// an authenticated connection as readiness evidence and as the first real
	// LSP session, rather than creating a throwaway session in the native cache.
	initial, err := waitPrivateListener(ctx, proc.done, socket, localipc.Dial)
	if err != nil {
		return proc, err
	}
	proc.mu.Lock()
	if proc.closing {
		proc.mu.Unlock()
		return proc, errors.Join(proc.errValue(), initial.Close())
	}
	proc.initial = initial
	proc.mu.Unlock()
	return proc, nil
}

func privateEnvironment(environment []string, tokenFile, ownerHandle string) []string {
	result := make([]string, 0, len(environment)+3)
	for _, item := range environment {
		key, _, ok := strings.Cut(item, "=")
		if ok && !strings.HasPrefix(key, "GOPLSD_") && key != "GOTELEMETRY" {
			result = append(result, item)
		}
	}
	return append(result, "GOPLSD_MCP_TOKEN_FILE="+tokenFile, "GOPLSD_OWNER_FD="+ownerHandle, "GOTELEMETRY=off")
}

func (p *process) wait() {
	err := p.cmd.Wait()
	p.adapter.Retire()
	err = errors.Join(err, p.adapter.Discovery().Close())
	p.mu.Lock()
	p.err = err
	p.closing = true
	initial := p.initial
	p.initial = nil
	sessions := make([]*Session, 0, len(p.sessions))
	for session := range p.sessions {
		sessions = append(sessions, session)
	}
	editors := make([]*EditorSession, 0, len(p.editors))
	for session := range p.editors {
		editors = append(editors, session)
	}
	p.mu.Unlock()
	if initial != nil {
		if closeErr := initial.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			p.mu.Lock()
			p.err = errors.Join(p.err, closeErr)
			p.mu.Unlock()
		}
	}
	for _, session := range editors {
		if closeErr := session.Close(); closeErr != nil {
			p.mu.Lock()
			p.err = errors.Join(p.err, closeErr)
			p.mu.Unlock()
		}
	}
	for _, session := range sessions {
		session.abort()
	}
	for _, session := range sessions {
		<-session.Done()
	}
	if closeErr := closeFile(p.owner); closeErr != nil {
		p.mu.Lock()
		p.err = errors.Join(p.err, closeErr)
		p.mu.Unlock()
	}
	if cleanupErr := os.RemoveAll(p.dir); cleanupErr != nil {
		p.mu.Lock()
		p.err = errors.Join(p.err, cleanupErr)
		p.mu.Unlock()
	}
	close(p.done)
}

func (p *process) errValue() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return failure(contract.CodeBackendFailure, contract.Identity{BackendEpoch: p.epoch}, p.err)
}

func (p *process) open(ctx context.Context, spec SessionSpec) (_ *Session, resultErr error) {
	spec.Identity.BackendEpoch = p.epoch
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return nil, failure(contract.CodeBackendFailure, spec.Identity, nil)
	}
	p.mu.Unlock()
	conn, err := p.takeConnection(ctx)
	if err != nil {
		return nil, failure(contract.CodeBackendFailure, spec.Identity, err)
	}
	environment := make(map[string]string, len(spec.Environment))
	for _, item := range spec.Environment {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	k, err := keeper.New(conn, keeper.Options{Identity: spec.Identity, Root: spec.Root, Roots: spec.Roots, Environment: environment, Settings: spec.Settings, Watcher: spec.Watcher})
	if err != nil {
		return nil, err
	}
	session := &Session{process: p, keeper: k, spec: spec, done: make(chan struct{}), closed: make(chan struct{})}
	go session.monitor()
	p.mu.Lock()
	if p.closing || channelClosed(k.Done()) {
		p.mu.Unlock()
		session.abort()
		<-session.Done()
		return nil, failure(contract.CodeBackendFailure, spec.Identity, nil)
	}
	p.sessions[session] = struct{}{}
	p.mu.Unlock()
	accepted := false
	defer func() {
		if !accepted {
			cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout)
			defer cancel()
			resultErr = errors.Join(resultErr, session.Close(cleanup))
		}
	}()
	if err := k.Initialize(ctx, p.adapter); err != nil {
		return nil, err
	}
	probe, err := p.adapter.ConnectMCP(ctx, k.Handle(), nil)
	if err != nil {
		return nil, err
	}
	session.initialize = probe.InitializeResult()
	if err := probe.Close(); err != nil {
		return nil, err
	}
	// A successful protocol probe is the only point where status can say ready.
	p.mu.Lock()
	if channelClosed(k.Done()) || p.closing {
		p.mu.Unlock()
		return nil, failure(contract.CodeBackendFailure, spec.Identity, k.Err())
	}
	session.ready = true
	p.mu.Unlock()
	accepted = true
	return session, nil
}

func (p *Pool) Status() []BackendStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := make([]BackendStatus, 0, len(p.entries))
	for key, e := range p.entries {
		status := BackendStatus{ShardKey: key, State: "starting"}
		if e.process != nil {
			proc := e.process
			proc.mu.Lock()
			status.Epoch = proc.epoch
			status.Sessions = len(proc.sessions) + len(proc.editors)
			status.State = "idle"
			for session := range proc.sessions {
				if session.ready {
					status.State = "ready"
					break
				}
			}
			for session := range proc.editors {
				if session.ready {
					status.State = "ready"
					break
				}
			}
			select {
			case <-proc.done:
				status.State = "failed"
			default:
			}
			proc.mu.Unlock()
		}
		result = append(result, status)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ShardKey < result[j].ShardKey })
	return result
}

// Restart drains a shard using only its owned process handle. New Open demand
// obtains a new epoch; callers must not replay in-flight calls automatically.
func (p *Pool) Restart(ctx context.Context, shard string) error {
	p.mu.Lock()
	e := p.entries[shard]
	if e != nil && !e.draining && !p.closed {
		e.draining = true
		e.drained = make(chan struct{})
		p.wg.Add(1)
		// #nosec G118 -- The pool owns this bounded drain; cancelling a caller
		// must not release the process slot before the owned child has exited.
		go p.drain(shard, e)
	}
	p.mu.Unlock()
	if e == nil {
		return nil
	}
	if e.drained == nil {
		return failure(contract.CodeNotReady, contract.Identity{}, nil)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.drained:
		return e.drainErr
	}
}

func (p *Pool) drain(shard string, e *entry) {
	defer p.wg.Done()
	<-e.ready
	if e.process != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout+2*time.Second)
		e.drainErr = e.process.stop(cleanup)
		cancel()
	} else {
		e.drainErr = e.err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries[shard] == e && (e.process == nil || channelClosed(e.process.done)) {
		delete(p.entries, shard)
	}
	close(e.drained)
}

func channelClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (p *Pool) DrainShard(ctx context.Context, shard string) error { return p.Restart(ctx, shard) }

func (p *process) stop(ctx context.Context) error {
	p.stopOnce.Do(func() { go p.stopOwned() })
	select {
	case <-p.stopped:
		return p.stopErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *process) stopOwned() {
	defer close(p.stopped)
	p.mu.Lock()
	p.closing = true
	initial := p.initial
	p.initial = nil
	sessions := make([]*Session, 0, len(p.sessions))
	for session := range p.sessions {
		sessions = append(sessions, session)
	}
	editors := make([]*EditorSession, 0, len(p.editors))
	for session := range p.editors {
		editors = append(editors, session)
	}
	p.mu.Unlock()
	if initial != nil {
		if err := initial.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			p.stopErr = errors.Join(p.stopErr, err)
		}
	}
	for _, session := range editors {
		p.stopErr = errors.Join(p.stopErr, session.Close())
	}
	// LSP shutdown is a courtesy to each keeper. Lifetime EOF ends every
	// session in the process, so a slow shutdown answer must not use up the
	// time the backend needs to exit and turn a clean stop into a kill.
	deadline := time.Now().Add(stopTimeout)
	sessionCtx, cancelSessions := context.WithDeadline(context.Background(), deadline.Add(-exitTimeout))
	sessionErrors := closeSessions(sessionCtx, sessions)
	cancelSessions()
	exitedFirst := channelClosed(p.done)
	p.adapter.Retire()
	// EOF is the graceful supervisor-lifetime stop signal in our pinned patch.
	p.stopErr = errors.Join(p.stopErr, closeFile(p.owner))
	exitCtx, cancelExit := context.WithDeadline(context.Background(), deadline)
	defer cancelExit()
	exited := true
	select {
	case <-p.done:
	case <-exitCtx.Done():
		exited = false
		// os.Process keeps the original child identity (pidfd on Linux). No PID
		// read from a file or network response reaches this operation.
		if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			p.stopErr = errors.Join(p.stopErr, err)
		}
		select {
		case <-p.done:
		case <-time.After(time.Second):
			p.stopErr = errors.New("owned backend did not terminate")
		}
	}
	for _, err := range sessionErrors {
		// A keeper that ended with its process, or that ran out of time before
		// the process exited on EOF, did not prevent the stop. An unanswered
		// shutdown still fails the stop when the backend also ignores EOF.
		if err == nil || exitedFirst || exited && errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		p.stopErr = errors.Join(p.stopErr, err)
	}
	select {
	case <-p.done:
		p.stopErr = errors.Join(p.stopErr, os.RemoveAll(p.dir))
	default:
	}
}

func closeSessions(ctx context.Context, sessions []*Session) []error {
	// One slow LSP shutdown must not consume the shared deadline before the
	// other keepers even begin releasing their transports.
	errorsBySession := make([]error, len(sessions))
	var closes sync.WaitGroup
	for i, session := range sessions {
		closes.Go(func() { errorsBySession[i] = session.Close(ctx) })
	}
	closes.Wait()
	return errorsBySession
}

func (p *Pool) Close(ctx context.Context) error {
	p.closeOnce.Do(func() {
		go func() {
			defer close(p.closedDone)
			p.mu.Lock()
			p.closed = true
			p.cancel()
			p.mu.Unlock()
			p.mu.Lock()
			entries := make([]*entry, 0, len(p.entries))
			for _, e := range p.entries {
				entries = append(entries, e)
			}
			p.mu.Unlock()
			var stops sync.WaitGroup
			errorsByEntry := make([]error, len(entries))
			for i, e := range entries {
				stops.Go(func() {
					<-e.ready
					if e.process != nil {
						// Each process owns its bounded escalation. The pool owns
						// the final join and lock even if a Close caller stops waiting.
						errorsByEntry[i] = e.process.stop(context.Background())
						<-e.process.done
					}
				})
			}
			stops.Wait()
			p.wg.Wait()
			p.mu.Lock()
			candidates := make([]*Candidate, 0, len(p.candidates))
			for candidate := range p.candidates {
				candidates = append(candidates, candidate)
			}
			p.closeErr = errors.Join(append(errorsByEntry, p.cleanupErr)...)
			p.mu.Unlock()
			for _, candidate := range candidates {
				p.closeErr = errors.Join(p.closeErr, candidate.remove())
			}
			p.closeErr = errors.Join(p.closeErr, p.lock.Close())
		}()
	})
	select {
	case <-p.closedDone:
		return p.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Session owns one keeper. Every OpenMCP creates a separate native MCP client.
type Session struct {
	process    *process
	keeper     *keeper.Client
	spec       SessionSpec
	initialize *mcp.InitializeResult
	ready      bool // guarded by process.mu
	done       chan struct{}
	doneOnce   sync.Once
	closeOnce  sync.Once
	closed     chan struct{}
	closeErr   error
}

func (s *Session) Identity() contract.Identity { return s.spec.Identity }
func (s *Session) Done() <-chan struct{}       { return s.done }
func (s *Session) Err() error                  { return s.keeper.Err() }
func (s *Session) InitializeResult() *mcp.InitializeResult {
	raw, err := json.Marshal(s.initialize)
	if err != nil {
		return nil
	}
	var result mcp.InitializeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil
	}
	return &result
}
func (s *Session) OpenMCP(ctx context.Context) (*backend.MCPConnection, error) {
	return s.process.adapter.ConnectMCP(ctx, s.keeper.Handle(), nil)
}
func (s *Session) Navigate(ctx context.Context, query keeper.Navigation) ([]keeper.Location, error) {
	return s.keeper.Navigate(ctx, query)
}
func (s *Session) NotifyChanges(ctx context.Context, events []keeper.FileEvent) error {
	return s.keeper.NotifyChanges(ctx, events)
}

// FenceChanges waits until the keeper's LSP connection has processed every
// preceding watched-file notification. The private sessions response also
// proves that the acknowledgement belongs to this keeper rather than another
// session in the shared backend process.
func (s *Session) FenceChanges(ctx context.Context) error {
	var state struct {
		Current string `json:"currentClientID"`
	}
	if err := s.keeper.Call(ctx, "gopls/sessions", nil, &state); err != nil {
		return err
	}
	if state.Current != s.keeper.Handle().SessionID {
		return failure(contract.CodeStaleGeneration, s.Identity(), nil)
	}
	return nil
}

func (s *Session) finish() {
	s.doneOnce.Do(func() {
		s.process.mu.Lock()
		s.ready = false
		delete(s.process.sessions, s)
		s.process.markIdleLocked(time.Now())
		s.process.mu.Unlock()
		close(s.done)
	})
}
func (s *Session) monitor() { <-s.keeper.Done(); s.finish() }
func (s *Session) abort()   { s.keeper.Abort() }

func (s *Session) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		go func() {
			defer close(s.closed)
			cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout)
			defer cancel()
			s.closeErr = s.keeper.Close(cleanup)
			// A caller deadline or failed shutdown request does not transfer
			// ownership of an unfinished reader/callback cleanup to nobody.
			<-s.keeper.Done()
			s.finish()
		}()
	})
	select {
	case <-s.closed:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Preserve interface checks near their owner; no fake protocol path is used.
var _ backend.KeeperConnection = (*keeper.Client)(nil)
var _ io.Writer = (*backend.Discovery)(nil)
var _ net.Listener = (*localipc.Listener)(nil)

func closeFile(file *os.File) error {
	err := file.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}
