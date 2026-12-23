package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
)

func lifecyclePool(t *testing.T, maximum int) *Pool {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "runtime")
	if err := localipc.Prepare(dir); err != nil {
		t.Fatal(err)
	}
	lock, err := localipc.Lock(dir, "backends.lock")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{options: Options{RuntimeDir: dir, MaxBackends: maximum}, lock: lock, ctx: ctx, cancel: cancel, entries: make(map[string]*entry), closedDone: make(chan struct{}), nextEpoch: 1, removeCandidateDir: os.RemoveAll}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := p.Close(ctx); errors.Is(err, context.DeadlineExceeded) {
			t.Error("pool cleanup did not join", err)
		}
	})
	return p
}

// These completion gates model a child whose bounded stop worker has returned
// but whose process completion has not been observed yet. They never signal PIDs.
func gatedProcess(t *testing.T) *process {
	t.Helper()
	p := &process{done: make(chan struct{}), stopped: make(chan struct{}), sessions: make(map[*Session]struct{})}
	p.stopOnce.Do(func() {})
	t.Cleanup(func() {
		if !channelClosed(p.done) {
			close(p.done)
		}
		if !channelClosed(p.stopped) {
			close(p.stopped)
		}
	})
	return p
}

func readyEntry(process *process) *entry {
	e := &entry{ready: make(chan struct{}), process: process}
	close(e.ready)
	return e
}

func lifecycleSpec(p *Pool, shard string) SessionSpec {
	return SessionSpec{Identity: contract.Identity{ContextID: shard, Generation: 1}, ShardKey: shard, Root: p.options.RuntimeDir}
}

func requireCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	failure, ok := errors.AsType[*contract.Error](err)
	if !ok || failure.Data().Code != code {
		t.Fatalf("error %v, want %s", err, code)
	}
}

func TestPoolCloseKeepsLockUntilEveryProcessCompletes(t *testing.T) {
	p := lifecyclePool(t, 2)
	one, two := gatedProcess(t), gatedProcess(t)
	close(one.stopped)
	close(two.stopped)
	p.entries["one"], p.entries["two"] = readyEntry(one), readyEntry(two)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Close(ctx) }()
	<-p.ctx.Done()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("close did not preserve caller cancellation", err)
	}
	assertLocked := func() {
		t.Helper()
		other, err := localipc.Lock(p.options.RuntimeDir, "backends.lock")
		if err == nil {
			if closeErr := other.Close(); closeErr != nil {
				t.Error(closeErr)
			}
			t.Fatal("runtime lock released before all process completion")
		}
		requireCode(t, err, contract.CodeNotReady)
	}
	assertLocked()
	close(one.done)
	assertLocked()
	close(two.done)
	select {
	case <-p.closedDone:
	case <-time.After(time.Second):
		t.Fatal("completed processes did not release pool")
	}
	lock, err := localipc.Lock(p.options.RuntimeDir, "backends.lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPoolReclaimsExitedOtherShardBeforeCapacityCheck(t *testing.T) {
	p := lifecyclePool(t, 1)
	old := gatedProcess(t)
	close(old.done)
	close(old.stopped)
	p.entries["old"] = readyEntry(old)
	attempted := errors.New("new shard launch attempted")
	p.launchBackend = func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error) {
		return nil, attempted
	}
	if _, err := p.Open(t.Context(), lifecycleSpec(p, "new")); !errors.Is(err, attempted) {
		t.Fatal("exited shard retained capacity", err)
	}
}

func TestFailedLaunchKeepsStartedChildUntilCompletion(t *testing.T) {
	p := lifecyclePool(t, 1)
	child := gatedProcess(t)
	close(child.stopped)
	readiness := errors.New("readiness failed while owned cleanup remains pending")
	calls := 0
	p.launchBackend = func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error) {
		calls++
		if calls == 1 {
			return child, readiness
		}
		return nil, readiness
	}
	if _, err := p.Open(t.Context(), lifecycleSpec(p, "first")); !errors.Is(err, readiness) {
		t.Fatal(err)
	}
	if len(p.Status()) != 1 {
		t.Fatal("started failed child lost ownership")
	}
	_, err := p.Open(t.Context(), lifecycleSpec(p, "other"))
	requireCode(t, err, contract.CodeResourceExhausted)
	close(child.done)
	if _, err := p.Open(t.Context(), lifecycleSpec(p, "other")); !errors.Is(err, readiness) {
		t.Fatal("finished failed child did not release capacity", err)
	}
	if calls != 2 {
		t.Fatal("unexpected launch count", calls)
	}
}

func TestDrainingShardReclaimsAfterLateProcessCompletion(t *testing.T) {
	p := lifecyclePool(t, 1)
	child := gatedProcess(t)
	child.stopErr = errors.New("bounded stop returned before completion")
	close(child.stopped)
	e := readyEntry(child)
	p.entries["old"] = e
	p.wg.Add(1)
	go p.reap("old", e, child)
	if err := p.Restart(t.Context(), "old"); !errors.Is(err, child.stopErr) {
		t.Fatal(err)
	}
	_, err := p.Open(t.Context(), lifecycleSpec(p, "old"))
	requireCode(t, err, contract.CodeNotReady)
	close(child.done)
	attempted := errors.New("replacement launch attempted")
	p.launchBackend = func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error) {
		return nil, attempted
	}
	if _, err := p.Open(t.Context(), lifecycleSpec(p, "new")); !errors.Is(err, attempted) {
		t.Fatal("late process completion wedged drain", err)
	}
}

func TestCloseSessionsStartsEveryKeeperBeforeWaiting(t *testing.T) {
	const count = 3
	proc := &process{done: make(chan struct{}), sessions: make(map[*Session]struct{})}
	root := t.TempDir()
	sessions := make([]*Session, count)
	peers := make([]net.Conn, count)
	started := make(chan int, count)
	for i := range count {
		client, peer := net.Pipe()
		keeperClient, err := keeper.New(client, keeper.Options{
			Root: root,
			Identity: contract.Identity{
				ContextID:    fmt.Sprintf("context-%d", i),
				BackendEpoch: 1,
				Generation:   1,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		session := &Session{process: proc, keeper: keeperClient, done: make(chan struct{}), closed: make(chan struct{})}
		proc.sessions[session] = struct{}{}
		sessions[i] = session
		peers[i] = peer
		go func(index int) {
			buffer := make([]byte, 1)
			if _, err := peer.Read(buffer); err != nil {
				return
			}
			started <- index
			if _, err := io.Copy(io.Discard, peer); err != nil {
				return
			}
		}(i)
	}
	t.Cleanup(func() {
		for _, peer := range peers {
			if err := peer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Error(err)
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	closed := make(chan []error, 1)
	go func() { closed <- closeSessions(ctx, sessions) }()
	for range count {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("keeper shutdowns were serialized")
		}
	}
	cancel()
	var closeErrors []error
	select {
	case closeErrors = <-closed:
	case <-time.After(time.Second):
		t.Fatal("parallel keeper shutdown did not honor its shared deadline")
	}
	if len(closeErrors) != count {
		t.Fatalf("close errors=%d, want %d", len(closeErrors), count)
	}
	for index, err := range closeErrors {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("session %d close error=%v, want context canceled", index, err)
		}
	}
	for _, peer := range peers {
		if err := peer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	}
	for index, session := range sessions {
		select {
		case <-session.closed:
		case <-time.After(time.Second):
			t.Fatalf("session %d cleanup did not finish", index)
		}
	}
	proc.mu.Lock()
	remaining := len(proc.sessions)
	proc.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("sessions remaining after cleanup: %d", remaining)
	}
}

func TestKeeperTerminationClearsBackendReadiness(t *testing.T) {
	p := lifecyclePool(t, 1)
	child := gatedProcess(t)
	close(child.stopped)
	conn, peer := net.Pipe()
	client, err := keeper.New(conn, keeper.Options{Root: p.options.RuntimeDir, Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Abort()
		if err := peer.Close(); err != nil {
			t.Error(err)
		}
	})
	session := &Session{process: child, keeper: client, ready: true, done: make(chan struct{})}
	child.sessions[session] = struct{}{}
	p.entries["one"] = readyEntry(child)
	go session.monitor()
	if p.Status()[0].State != "ready" {
		t.Fatal("fixture not ready")
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("keeper termination not observed")
	}
	if state := p.Status()[0].State; state == "ready" {
		t.Fatal("dead keeper remained ready")
	}
	if count := p.Status()[0].Sessions; count != 0 {
		t.Fatal("terminated keeper remained owned after Done", count)
	}
}

func TestQualificationDiagnosticUnwrapKeepsJoinedCauses(t *testing.T) {
	first, second := errors.New("qualification detail"), errors.New("cleanup detail")
	got := unwrap(errors.Join(fmt.Errorf("wrapper: %w", first), fmt.Errorf("wrapper: %w", second)))
	if !errors.Is(got, first) || !errors.Is(got, second) {
		t.Fatal("joined diagnostic branch lost", got)
	}
}

func TestPackageLoadDiagnosticRemainsPrivateAndBounded(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/diagnostic\n\ngo 1.26.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package diagnostic\nimport _ \"example.invalid/missing-private-import\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := os.Environ()
	for key, value := range map[string]string{"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOFLAGS": "-mod=readonly"} {
		environment = setEnv(environment, key, value)
	}
	spec := SessionSpec{Root: root, ModuleRoots: []string{root}, GoExecutable: fixtureGoExecutable(t), Environment: environment}
	refused, ok := errors.AsType[*contract.Error](DiagnoseWorkspace(t.Context(), t.TempDir(), spec))
	if !ok {
		t.Fatal("a project without one complete package was accepted")
	}
	err := errors.Unwrap(refused)
	if err == nil || !strings.Contains(err.Error(), "example.invalid/missing-private-import") {
		t.Fatal("missing import diagnostic lost", err)
	}
	if code := gocommandguard.PackageLoadCode(err); code != contract.CodeModuleInputsUnavailable {
		t.Fatalf("missing module inputs code = %s, want %s", code, contract.CodeModuleInputsUnavailable)
	}
	public := failure(contract.CodeWorkspaceLoadFailed, contract.Identity{}, err)
	if strings.Contains(public.Error(), "missing-private-import") {
		t.Fatal("private diagnostic crossed public boundary")
	}
	if got := packageDiagnostic("load", strings.Repeat("x", 8192)); len(got.Error()) > 4102 {
		t.Fatal("diagnostic not bounded")
	}
}

type gatedWatcherCleanup struct {
	registered chan struct{}
	stopping   chan struct{}
	released   chan struct{}
}

func (w *gatedWatcherCleanup) Register(string, json.RawMessage) error {
	close(w.registered)
	return nil
}
func (w *gatedWatcherCleanup) Unregister(string) error { close(w.stopping); <-w.released; return nil }

func TestSessionDoneWaitsForKeeperCallbackCleanup(t *testing.T) {
	p := lifecyclePool(t, 1)
	child := gatedProcess(t)
	close(child.stopped)
	conn, peer := net.Pipe()
	watcher := &gatedWatcherCleanup{registered: make(chan struct{}), stopping: make(chan struct{}), released: make(chan struct{})}
	client, err := keeper.New(conn, keeper.Options{Root: p.options.RuntimeDir, Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 1}, Watcher: watcher})
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	t.Cleanup(func() {
		release.Do(func() { close(watcher.released) })
		client.Abort()
		if err := peer.Close(); err != nil {
			t.Error(err)
		}
	})
	session := &Session{process: child, keeper: client, ready: true, done: make(chan struct{}), closed: make(chan struct{})}
	child.sessions[session] = struct{}{}
	go session.monitor()
	written := make(chan error, 1)
	go func() {
		if err := peer.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			written <- err
			return
		}
		body := `{"jsonrpc":"2.0","id":1,"method":"client/registerCapability","params":{"registrations":[{"id":"owned","method":"workspace/didChangeWatchedFiles","registerOptions":{}}]}}`
		_, err := fmt.Fprintf(peer, "Content-Length: %d\r\n\r\n%s", len(body), body)
		written <- err
	}()
	select {
	case <-watcher.registered:
	case <-time.After(time.Second):
		t.Fatal("registration not installed")
	}
	session.abort()
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	select {
	case <-watcher.stopping:
	case <-time.After(time.Second):
		t.Fatal("callback cleanup not started")
	}
	select {
	case <-session.Done():
		t.Fatal("Session.Done preceded keeper cleanup completion")
	default:
	}
	child.mu.Lock()
	owned := len(child.sessions)
	child.mu.Unlock()
	if owned != 1 {
		t.Fatal("unfinished keeper cleanup lost process ownership", owned)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := session.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("close wait ignored cancellation", err)
	}
	select {
	case <-session.Done():
		t.Fatal("cancelled close abandoned keeper cleanup")
	default:
	}
	release.Do(func() { close(watcher.released) })
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("finished cleanup did not complete session")
	}
	select {
	case <-session.closed:
	case <-time.After(time.Second):
		t.Fatal("close worker did not join keeper cleanup")
	}
	child.mu.Lock()
	owned = len(child.sessions)
	child.mu.Unlock()
	if owned != 0 {
		t.Fatal("completed keeper cleanup retained process ownership", owned)
	}
}

// A backend that is not ready yet is reported as a backend, not as one of
// the commands that the service runs.
func TestLiveUsageKnowsAStartingBackend(t *testing.T) {
	p := lifecyclePool(t, 1)
	launched, release := make(chan struct{}), make(chan struct{})
	refused := errors.New("not ready")
	p.launchBackend = func(_ context.Context, options Options, _ SessionSpec, _ *backend.Executable, _ uint64) (*process, error) {
		options.started(os.Getpid())
		close(launched)
		<-release
		return nil, refused
	}
	opened := make(chan error, 1)
	go func() {
		_, err := p.Open(t.Context(), lifecycleSpec(p, "one"))
		opened <- err
	}()
	<-launched
	backends, _, _ := p.LiveUsage()
	if len(backends) != 1 || backends[0].Epoch != 2 {
		t.Errorf("starting backends: %+v", backends)
	}
	close(release)
	if err := <-opened; !errors.Is(err, refused) {
		t.Fatal(err)
	}
	if backends, _, _ = p.LiveUsage(); len(backends) != 0 {
		t.Fatalf("a failed start is still reported: %+v", backends)
	}
}
