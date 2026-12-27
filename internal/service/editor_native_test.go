package service

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/engine"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/testdir"
	"github.com/go-extras/goplsd/internal/watch"
)

type editorFixture struct {
	s          *Service
	pool       *supervisor.Pool
	runtimeDir string
	root       string
	stop       context.CancelFunc
	served     chan error
	closed     bool
	// sentinel is the log of a gopls executable placed first on PATH for
	// an engine fixture. It exists only if something launched gopls.
	sentinel string
}

func newEditorFixture(t *testing.T, ctx context.Context, limits manager.Options) *editorFixture {
	t.Helper()
	return newEditorFixtureWithProfiles(t, ctx, limits, nil)
}

func newEditorFixtureWithProfiles(t *testing.T, ctx context.Context, limits manager.Options, profiles map[string]project.Profile) *editorFixture {
	t.Helper()
	return newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{profiles: profiles})
}

// editorFixtureSetup selects how a native fixture starts.
type editorFixtureSetup struct {
	profiles  map[string]project.Profile
	persister *semanticindex.Persister
	// dirs, when set, outlive the fixture. With restart they already hold
	// the registered checkout of an earlier fixture, as after a daemon
	// restart.
	dirs    *editorFixtureDirs
	restart bool
	// embedded serves the fixture from the in-process engine instead of a
	// private backend process; sharing enables its package sharing.
	embedded bool
	sharing  bool
	// previousEngine simulates another broker build using the same store.
	previousEngine bool
	// recording, when set, keeps the contract harness's results.
	recording *baselineRecording
}

// editorFixtureDirs outlive a fixture when a test restarts the service over
// them. sentinel holds the gopls that engine fixtures put first on PATH; it
// stays the same across restarts, because the profile environment is part of
// persisted artifact identities.
type editorFixtureDirs struct{ runtime, config, root, sentinel string }

func newEditorFixtureDirs(t *testing.T) *editorFixtureDirs {
	t.Helper()
	c := qt.New(t)
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gde-"+rand.Text()[:12])
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	return &editorFixtureDirs{runtime: runtimeDir, config: filepath.Join(t.TempDir(), "config"), root: t.TempDir(), sentinel: t.TempDir()}
}

type fixtureEngineFactory struct{ *engine.Factory }

func (f fixtureEngineFactory) Open(ctx context.Context, spec manager.Spec, generation uint64, subscriptions *watch.Set) (manager.Session, error) {
	if slices.Contains(spec.Environment, "CGO_ENABLED=1") {
		// The engine uses this test binary for cgo tool adapters. Keep race
		// checking enabled in those children without a one-second exit delay
		// on every compiler and pkg-config invocation.
		spec.Environment = append(slices.Clone(spec.Environment), "GORACE=atexit_sleep_ms=0")
	}
	return f.Factory.Open(ctx, spec, generation, subscriptions)
}

func newEditorFixtureWith(t *testing.T, ctx context.Context, limits manager.Options, setup editorFixtureSetup) *editorFixture {
	t.Helper()
	c := qt.New(t)
	backendPath := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	embedded := setup.embedded
	if backendPath == "" && !embedded {
		t.Skip("native private backend not selected")
	}
	dirs := setup.dirs
	if dirs == nil {
		dirs = newEditorFixtureDirs(t)
	}
	runtimeDir := dirs.runtime
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	var s *Service
	var pool *supervisor.Pool
	var err error
	var sentinel string
	if embedded {
		// The embedded engine runs the go command on PATH; put the test's
		// SDK first so that it is the one the profile selects. No backend
		// executable is available: a gopls first on PATH records any launch.
		t.Setenv("GOPLSD_TEST_PRIVATE_GOPLS", "")
		path := filepath.Dir(testGo(t)) + string(os.PathListSeparator) + os.Getenv("PATH")
		if runtime.GOOS != "windows" {
			dir := dirs.sentinel
			sentinel = filepath.Join(dir, "launched")
			script := "#!/bin/sh\necho \"$@\" >> '" + sentinel + "'\nexit 1\n"
			c.Assert(os.WriteFile(filepath.Join(dir, "gopls"), []byte(script), 0o700), qt.IsNil) // #nosec G306 -- the sentinel must be executable.
			path = dir + string(os.PathListSeparator) + path
		}
		t.Setenv("PATH", path)
		t.Cleanup(func() { engine.New(engine.Options{Log: io.Discard}) }) // restore the process default
		// The packaged or locally built broker runs the cgo adapters. A
		// race-instrumented test binary adds startup work to each compiler
		// invocation, even with its race exit delay disabled.
		adapter := os.Getenv("GOPLSD_TEST_CGO_ADAPTER")
		if adapter == "" {
			adapter = os.Getenv("GOPLSD_TEST_BINARY")
		}
		factory, err := engine.NewFactory(engine.Options{Log: io.Discard, Sharing: setup.sharing,
			CgoToolAdapter: adapter}, runtimeDir, 1)
		c.Assert(err, qt.IsNil)
		identity := factory.Identity()
		if setup.previousEngine {
			identity = "embedded:previous-build"
		}
		s, err = New(Config{RuntimeDir: runtimeDir, ConfigDir: dirs.config, Go: testGo(t), Environment: os.Environ(), BackendIdentity: identity, Limits: limits, Logger: newFailureLogger(t), persister: setup.persister}, fixtureEngineFactory{factory})
		c.Assert(err, qt.IsNil)
		s.editors, err = editor.New(loggedEditorBackend{factory, s.config.Logger}, limits, s.config.Logger)
		c.Assert(err, qt.IsNil)
		s.embedded = true
		s.backendStatus = factory.Status
	} else {
		pool, err = supervisor.New(supervisor.Options{RuntimeDir: runtimeDir, Executable: backendPath, Manifest: backendPath + ".manifest.json", MaxBackends: 2, IdleTTL: limits.IdleTTL, MaxSessionsPerShard: limits.MaxSessionsPerShard})
		c.Assert(err, qt.IsNil)
		s, err = New(Config{RuntimeDir: runtimeDir, ConfigDir: dirs.config, Go: testGo(t), Environment: os.Environ(), BackendIdentity: pool.Identity(), Limits: limits, Logger: newFailureLogger(t), persister: setup.persister}, &poolFactory{pool: pool})
		c.Assert(err, qt.IsNil)
		s.editors, err = editor.New(loggedEditorBackend{editor.PoolBackend(pool), s.config.Logger}, limits, s.config.Logger)
		c.Assert(err, qt.IsNil)
		s.backendStatus = func() any { return pool.Status() }
		s.backendIdentity = pool.Identity
	}
	s.editors.ShareCheckouts(s.manager.ObserveCheckout)
	root := dirs.root
	if !setup.restart {
		c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/editorfixture\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
		writeEditorSource(t, root, "Disk")
		c.Assert(os.WriteFile(filepath.Join(root, "external.go"), []byte("package fixture\nfunc BeforeSignal() {}\n"), 0o600), qt.IsNil)
	}
	serveCtx, stop := context.WithCancel(ctx)
	f := &editorFixture{s: s, pool: pool, root: root, runtimeDir: runtimeDir, stop: stop, served: make(chan error, 1), sentinel: sentinel}
	go func() { f.served <- s.Serve(serveCtx) }()
	t.Cleanup(func() { f.close(t) })
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, dialErr := Dial(ctx, runtimeDir)
		if dialErr == nil {
			c.Assert(conn.Close(), qt.IsNil)
			break
		}
		select {
		case serveErr := <-f.served:
			f.served <- serveErr
			t.Fatalf("native service failed before readiness: %v", serveErr)
		case <-ctx.Done():
			t.Fatal("native service readiness expired")
		case <-ticker.C:
		}
	}
	if !setup.restart {
		added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none", Profiles: setup.profiles}})
		c.Assert(added.Error, qt.IsNil)
	}
	return f
}

func (f *editorFixture) close(t *testing.T) {
	t.Helper()
	if f.closed {
		return
	}
	f.closed = true
	f.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	c := qt.New(t)
	c.Check(f.s.Close(ctx), qt.IsNil)
	if f.pool != nil {
		c.Check(f.pool.Close(ctx), qt.IsNil)
	}
	select {
	case err := <-f.served:
		c.Check(err, qt.IsNil)
	case <-ctx.Done():
		t.Error("editor service workers did not terminate")
	}
	if f.pool != nil {
		c.Check(f.pool.Status(), qt.HasLen, 0)
	}
	c.Check(f.s.editors.List(), qt.HasLen, 0)
	if f.sentinel != "" {
		launches, err := os.ReadFile(f.sentinel)
		c.Check(os.IsNotExist(err), qt.IsTrue, qt.Commentf("an engine fixture launched gopls: %s", launches))
	}
}

func editorSource(marker string) string {
	return "package fixture\n\nfunc " + marker + "Marker() {}\nfunc Use() { " + marker + "Marker() }\n"
}

func writeEditorSource(t *testing.T, root, marker string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte(editorSource(marker)), 0o600), qt.IsNil)
}

func openEditor(t *testing.T, ctx context.Context, f *editorFixture, name, marker string) (*keeper.Client, editor.Info, func()) {
	t.Helper()
	return openEditorAt(t, ctx, f, f.root, name, marker)
}

func openEditorAt(t *testing.T, ctx context.Context, f *editorFixture, root, name, marker string) (*keeper.Client, editor.Info, func()) {
	t.Helper()
	return openConfiguredEditor(t, ctx, f, root, name, marker, true)
}

func openConfiguredEditor(t *testing.T, ctx context.Context, f *editorFixture, root, name, marker string, configuration bool) (*keeper.Client, editor.Info, func()) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, f.runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Now().Add(60*time.Second)), qt.IsNil)
	c.Assert(json.NewEncoder(conn).Encode(Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: root}, ClientName: name}), qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var ack Response
	c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
	c.Assert(ack.Error, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Time{}), qt.IsNil)
	client, err := keeper.New(&bufferedConnection{Conn: conn, reader: reader}, keeper.Options{Identity: contract.Identity{ContextID: "scripted-editor", BackendEpoch: 1}, Root: root})
	c.Assert(err, qt.IsNil)
	abortClient := ownFixtureCleanup(t, client.Abort)
	var initialized json.RawMessage
	c.Assert(client.Call(ctx, "initialize", map[string]any{
		"processId": os.Getpid(), "clientInfo": map[string]any{"name": name},
		"rootUri": keeper.FileURI(root), "workspaceFolders": []map[string]string{{"uri": keeper.FileURI(root), "name": name}},
		"capabilities":          map[string]any{"window": map[string]any{"workDoneProgress": true}, "workspace": map[string]any{"configuration": configuration, "workspaceFolders": true}},
		"initializationOptions": map[string]any{"verboseWorkDoneProgress": true},
	}, &initialized), qt.IsNil)
	c.Assert(string(initialized), qt.Contains, "gopls")
	c.Assert(string(initialized), qt.Not(qt.Contains), "gopls.start_debugging")
	c.Assert(client.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)
	c.Assert(client.Notify(ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": keeper.FileURI(filepath.Join(root, "api.go")), "languageId": "go", "version": 1, "text": editorSource(marker),
	}}), qt.IsNil)
	// Observe native initial-workspace completion before checking the overlay.
	// A semantic request still fences didOpen after that completion.
	loadErr := client.AwaitInitialLoad(ctx)
	var symbols json.RawMessage
	symbolErr := client.Call(ctx, "workspace/symbol", map[string]any{"query": marker + "Marker"}, &symbols)
	if loadErr != nil || symbolErr != nil || !strings.Contains(string(symbols), marker+"Marker") {
		canonical, canonicalErr := project.CanonicalPath(root)
		t.Logf("editor fixture root=%q canonical=%q (%v), initial load: %v", root, canonical, canonicalErr, loadErr)
		logEditorNativeState(t, ctx, client, keeper.FileURI(filepath.Join(root, "api.go")))
	}
	c.Assert(loadErr, qt.IsNil)
	c.Assert(symbolErr, qt.IsNil)
	c.Assert(string(symbols), qt.Contains, marker+"Marker")
	// A native editor cannot enable an unauthenticated debug listener or route
	// the same effect through a forged lazy code-action resolution.
	for _, blocked := range []struct {
		method string
		params any
	}{
		{"workspace/executeCommand", map[string]any{"command": "gopls.start_debugging", "arguments": []any{map[string]any{"Addr": "127.0.0.1:0"}}}},
		{"codeAction/resolve", map[string]any{"title": "unsafe", "data": map[string]any{"command": "gopls.start_debugging", "arguments": []any{map[string]any{"Addr": "127.0.0.1:0"}}}}},
	} {
		err := client.Call(ctx, blocked.method, blocked.params, new(json.RawMessage))
		c.Assert(err, qt.IsNotNil)
		// keeper.Call exposes a fixed public failure and retains the exact
		// LSP response as its cause. Verify that the broker sent the refusal.
		cause := errors.Unwrap(err)
		c.Assert(cause, qt.IsNotNil)
		c.Assert(cause.Error(), qt.Contains, "command is not permitted")
	}
	c.Assert(client.Call(ctx, "workspace/symbol", map[string]any{"query": marker + "Marker"}, &symbols), qt.IsNil)
	info := waitEditor(t, ctx, f.s, name)
	return client, info, abortClient
}

func logEditorNativeState(t *testing.T, parent context.Context, client *keeper.Client, uri string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	for _, request := range []struct {
		method string
		params any
	}{
		{"workspace/executeCommand", map[string]any{"command": "gopls.views", "arguments": []any{}}},
		{"textDocument/documentSymbol", map[string]any{"textDocument": map[string]string{"uri": uri}}},
		{"workspace/symbol", map[string]string{"query": "Marker"}},
	} {
		var result json.RawMessage
		err := client.Call(ctx, request.method, request.params, &result)
		if len(result) > 8192 {
			result = result[:8192]
		}
		t.Logf("editor native %s: %s; error=%v; cause=%v", request.method, result, err, errors.Unwrap(err))
	}
}

func waitEditor(t *testing.T, ctx context.Context, s *Service, name string) editor.Info {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, info := range s.editors.List() {
			if info.Client == name && info.State == "ready" {
				return info
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("editor %q did not become ready: %+v", name, s.editors.List())
		case <-ticker.C:
		}
	}
}

// nativeInitializeAttempts bounds how often a native test client repeats an
// initialize that the daemon answered with not_ready.
const nativeInitializeAttempts = 5

func selectedNativeClient(t *testing.T, ctx context.Context, runtimeDir string, selection bridge.Selection) (*mcp.ClientSession, func()) {
	t.Helper()
	c := qt.New(t)
	for attempt := 1; ; attempt++ {
		session, err := connectNativeClient(t, ctx, runtimeDir, selection)
		// not_ready is a retryable answer (docs/contracts.md). An indexed
		// context gives it when a file event from the fixture's own setup
		// reaches the first load, and macOS can deliver such events late.
		if err != nil && attempt < nativeInitializeAttempts && notReadyFailure(err) {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
				continue
			}
		}
		c.Assert(err, qt.IsNil)
		closeClient := ownFixtureCleanup(t, func() { c.Check(session.Close(), qt.IsNil) })
		return session, closeClient
	}
}

func connectNativeClient(t *testing.T, ctx context.Context, runtimeDir string, selection bridge.Selection) (*mcp.ClientSession, error) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(json.NewEncoder(conn).Encode(Request{Version: 1, Operation: "mcp", Selection: selection}), qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var ack Response
	c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
	c.Assert(ack.Error, qt.IsNil)
	client := mcp.NewClient(&mcp.Implementation{Name: "editor-integration-agent", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(ctx, bridge.NewTransport(conn, reader), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			return nil, errors.Join(err, closeErr)
		}
		return nil, err
	}
	return session, nil
}

// notReadyFailure reports whether err carries the contract code not_ready in
// its JSON-RPC error data.
func notReadyFailure(err error) bool {
	rpc, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || len(rpc.Data) == 0 {
		return false
	}
	var failure contract.Failure
	return json.Unmarshal(rpc.Data, &failure) == nil && failure.Code == contract.CodeNotReady
}

func TestNativeEditorIsolation(t *testing.T) { runEditorIsolation(t, editorFixtureSetup{}) }

// The embedded engine keeps editors isolated in the same way, and a restart
// starts a new epoch.
func TestEngineEditorIsolation(t *testing.T) {
	runEditorIsolation(t, editorFixtureSetup{embedded: true})
}

func runEditorIsolation(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour // requests must recover missed watcher events
	f := newEditorFixtureWith(t, ctx, limits, setup)
	alpha, alphaInfo, abortAlpha := openEditor(t, ctx, f, "editor A", "Alpha")
	beta, betaInfo, abortBeta := openEditor(t, ctx, f, "editor B", "Beta")
	c.Assert(alphaInfo.Handle, qt.Not(qt.Equals), betaInfo.Handle)
	c.Assert(alphaInfo.Identity.BackendEpoch, qt.Equals, betaInfo.Identity.BackendEpoch)
	c.Assert(alphaInfo.NativeSession, qt.Not(qt.Equals), betaInfo.NativeSession)
	a, closeA := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: alphaInfo.Handle})
	b, closeB := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: betaInfo.Handle})
	disk, closeDisk := nativeClient(t, ctx, f.runtimeDir, f.root)
	assertMarkers := func(diskMarker string) {
		t.Helper()
		for _, test := range []struct {
			name    string
			session *mcp.ClientSession
			marker  string
		}{{"alpha", a, "Alpha"}, {"beta", b, "Beta"}, {"disk", disk, diskMarker}} {
			result := nativeText(t, ctx, test.session, "go_search", map[string]any{"query": "Marker"})
			c.Assert(result, qt.Contains, test.marker+"Marker", qt.Commentf("%s", test.name))
			for _, other := range []string{"Alpha", "Beta", diskMarker} {
				if other != test.marker {
					c.Assert(result, qt.Not(qt.Contains), other+"Marker")
				}
			}
		}
	}
	assertMarkers("Disk")
	uri := keeper.FileURI(filepath.Join(f.root, "api.go"))
	for _, test := range []struct {
		name   string
		client *keeper.Client
	}{{"alpha", alpha}, {"beta", beta}} {
		var definition json.RawMessage
		c.Assert(test.client.Call(ctx, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 3, "character": 15}}, &definition), qt.IsNil)
		c.Assert(string(definition), qt.Contains, `"line":2`)
		var rename json.RawMessage
		c.Assert(test.client.Call(ctx, "textDocument/rename", map[string]any{"textDocument": map[string]any{"uri": uri}, "position": map[string]int{"line": 2, "character": 8}, "newName": "Renamed" + test.name}, &rename), qt.IsNil)
		c.Assert(string(rename), qt.Contains, "Renamed"+test.name)
		c.Assert(string(rename), qt.Contains, `"version":1`)
	}
	// Different unsaved diagnostics must remain owned by their editor session.
	c.Assert(alpha.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []map[string]string{{"text": editorSource("Alpha") + "var broken = MissingAlpha\n"}}}), qt.IsNil)
	var fenced json.RawMessage
	c.Assert(alpha.Call(ctx, "workspace/symbol", map[string]any{"query": "AlphaMarker"}, &fenced), qt.IsNil)
	c.Assert(nativeText(t, ctx, a, "go_diagnostics", map[string]any{"files": []string{filepath.Join(f.root, "api.go")}}), qt.Contains, "MissingAlpha")
	c.Assert(nativeText(t, ctx, b, "go_diagnostics", map[string]any{"files": []string{filepath.Join(f.root, "api.go")}}), qt.Not(qt.Contains), "MissingAlpha")
	c.Assert(alpha.Notify(ctx, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 3}, "contentChanges": []map[string]string{{"text": editorSource("Alpha")}}}), qt.IsNil)
	c.Assert(alpha.Call(ctx, "workspace/symbol", map[string]any{"query": "AlphaMarker"}, &fenced), qt.IsNil)
	for _, name := range []string{"api.go", "external.go"} {
		path := filepath.Join(f.root, name)
		if name == "api.go" {
			writeEditorSource(t, f.root, "Save")
		} else {
			c.Assert(os.WriteFile(path, []byte("package fixture\nfunc ChangeSignal() {}\n"), 0o600), qt.IsNil)
		}
	}
	// An ordinary disk save rebuilds the disk keeper. Neither editor may lose
	// its buffer or document version, and their unopened file must see the update.
	c.Assert(nativeText(t, ctx, disk, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "SaveMarker")
	assertMarkers("Save")
	for _, agent := range []*mcp.ClientSession{a, b, disk} {
		c.Assert(nativeText(t, ctx, agent, "go_search", map[string]any{"query": "Signal"}), qt.Contains, "ChangeSignal")
	}
	result, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "go_rename_symbol", Arguments: map[string]any{"file": filepath.Join(f.root, "api.go"), "symbol": "AlphaMarker", "new_name": "RenamedAlpha"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
	c.Assert(contentText(result), qt.Contains, "RenamedAlpha")
	data, err := json.Marshal(result.GetMeta()[bridge.MetadataKey])
	c.Assert(err, qt.IsNil)
	var metadata manager.Metadata
	c.Assert(json.Unmarshal(data, &metadata), qt.IsNil)
	c.Assert(metadata.EditorSession, qt.Equals, alphaInfo.Handle)
	c.Assert(metadata.Documents[uri], qt.Equals, int32(3))
	// Closing one editor must invalidate its handle without stopping B or disk.
	c.Assert(alpha.Close(ctx), qt.IsNil)
	abortAlpha()
	closeA()
	_, err = f.s.Attach(ctx, bridge.Selection{EditorSession: alphaInfo.Handle}, "stale")
	c.Assert(err, qt.IsNotNil)
	c.Assert(nativeText(t, ctx, b, "go_search", map[string]any{"query": "BetaMarker"}), qt.Contains, "BetaMarker")
	closeB()
	closeDisk()
	restarted := f.s.Control(ctx, Request{Version: 1, Operation: "backend.restart", ID: betaInfo.ShardKey})
	c.Assert(restarted.Error, qt.IsNil)
	abortBeta()
	_, err = f.s.Attach(ctx, bridge.Selection{EditorSession: betaInfo.Handle}, "old-epoch")
	c.Assert(err, qt.IsNotNil)
	// A new connection supplies its own overlays after restart; no replay is
	// invented by the broker from the disconnected editor's old buffers.
	_, next, abortNext := openEditor(t, ctx, f, "editor reconnect", "Next")
	c.Assert(next.Identity.BackendEpoch, qt.Not(qt.Equals), betaInfo.Identity.BackendEpoch)
	c.Assert(next.Handle, qt.Not(qt.Equals), betaInfo.Handle)
	reconnected, closeReconnected := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: next.Handle})
	c.Assert(nativeText(t, ctx, reconnected, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "NextMarker")
	closeReconnected()
	abortNext()
}

// Raw sockets are admitted only by the authenticated broker. Unsupported
// selections fail before any native process can be started.
func TestNativeEditorAndIndexedMCPIsolation(t *testing.T) {
	runEditorAndIndexedMCPIsolation(t, editorFixtureSetup{})
}

func TestEngineEditorAndIndexedMCPIsolation(t *testing.T) {
	runEditorAndIndexedMCPIsolation(t, editorFixtureSetup{embedded: true})
}

func runEditorAndIndexedMCPIsolation(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.PollInterval = time.Hour
	setup.profiles = map[string]project.Profile{
		"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"},
	}
	f := newEditorFixtureWith(t, ctx, limits, setup)
	native, _, _ := openEditor(t, ctx, f, "native-oracle", "Disk")
	indexed, _ := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Indexed: true})
	path, err := project.CanonicalPath(filepath.Join(f.root, "api.go"))
	c.Assert(err, qt.IsNil)
	editorURI := keeper.FileURI(filepath.Join(f.root, "api.go"))
	diskText := editorSource("Disk")
	arguments := map[string]any{"uri": watch.PathURI(path), "byteOffset": strings.LastIndex(diskText, "DiskMarker")}
	query := func(method string, line int) []indexLocation {
		t.Helper()
		var locations []indexLocation
		err := native.Call(ctx, method, map[string]any{
			"textDocument": map[string]any{"uri": editorURI}, "position": map[string]int{"line": line, "character": 15},
			"context": map[string]bool{"includeDeclaration": true},
		}, &locations)
		c.Assert(err, qt.IsNil, qt.Commentf("native response cause: %v", errors.Unwrap(err)))
		for i, location := range locations {
			p, err := watch.URIPath(location.URI)
			c.Assert(err, qt.IsNil)
			p, err = project.CanonicalPath(p)
			c.Assert(err, qt.IsNil)
			locations[i].URI = watch.PathURI(p)
		}
		return locations
	}
	definition := callIndexedTool(t, ctx, indexed, indexDefinition, arguments)
	c.Assert(definition.Locations, qt.DeepEquals, query("textDocument/definition", 3))
	references := callIndexedTool(t, ctx, indexed, indexReferences, arguments)
	c.Assert(references.Locations, qt.ContentEquals, query("textDocument/references", 3))

	// Change only the editor buffer. The saved-file index must still match the
	// saved result, even when the buffers belong to the same resolved context.
	overlay := strings.Replace(diskText, "func DiskMarker", "// Unsaved editor line.\nfunc DiskMarker", 1)
	c.Assert(native.Notify(ctx, "textDocument/didChange", map[string]any{
		"textDocument": map[string]any{"uri": editorURI, "version": 2}, "contentChanges": []map[string]string{{"text": overlay}},
	}), qt.IsNil)
	editorDefinition := query("textDocument/definition", 4)
	c.Assert(editorDefinition, qt.HasLen, 1)
	c.Assert(editorDefinition[0].Range.Start.Line, qt.Equals, 3)
	diskQueries := []map[string]any{
		{"operation": "definition", "uri": arguments["uri"], "byteOffset": arguments["byteOffset"]},
		{"operation": "references", "uri": arguments["uri"], "byteOffset": arguments["byteOffset"]},
	}
	diskBatch, initial := callIndexedBatchVersion(t, ctx, indexed, "", diskQueries...)
	c.Assert(diskBatch, qt.DeepEquals, [][]indexLocation{definition.Locations, references.Locations})
	c.Assert(initial.Fresh, qt.IsTrue)
	c.Assert(initial.Snapshot, qt.Not(qt.Equals), "")
	prior := f.s.manager.Status().Contexts[0].Identity

	assertOriginal := func(locations [][]indexLocation, pinned manager.Metadata) {
		t.Helper()
		c.Assert(locations, qt.DeepEquals, diskBatch)
		c.Assert(pinned.Snapshot, qt.Equals, initial.Snapshot)
		c.Assert(pinned.Identity, qt.Equals, initial.Identity)
		c.Assert(pinned.Fresh, qt.IsFalse)
	}
	assertOriginal(callIndexedBatchVersion(t, ctx, indexed, initial.Snapshot, diskQueries...))
	saved := strings.Replace(diskText, "func DiskMarker", "// Saved line one.\n// Saved line two.\nfunc DiskMarker", 1)
	c.Assert(os.WriteFile(path, []byte(saved), 0o600), qt.IsNil)
	// A native checkout event can publish the successor before the old token
	// arrives. An accepted token must still return exactly the original ranges.
	wire, err := indexed.CallTool(ctx, &mcp.CallToolParams{Name: indexBatch,
		Arguments: map[string]any{"queries": diskQueries, "snapshot": initial.Snapshot}})
	c.Assert(err, qt.IsNil)
	if wire.IsError {
		assertIndexedSnapshotFailure(t, wire, contract.CodeStaleGeneration)
	} else {
		assertOriginal(decodeIndexedBatch(t, wire, len(diskQueries)))
	}
	offset := strings.LastIndex(saved, "DiskMarker")
	c.Assert(offset > len(diskText), qt.IsTrue) // A lookup against the old generation cannot answer this offset.
	savedBatch, successor := callIndexedBatchVersion(t, ctx, indexed, "",
		map[string]any{"operation": "definition", "uri": arguments["uri"], "byteOffset": offset},
		map[string]any{"operation": "references", "uri": arguments["uri"], "byteOffset": offset, "includeDeclaration": false})
	c.Assert(savedBatch[0], qt.HasLen, 1)
	c.Assert(savedBatch[0][0].Range.Start.Line, qt.Equals, 4)
	c.Assert(savedBatch[1], qt.HasLen, 1)
	c.Assert(savedBatch[1][0].Range.Start.Line, qt.Equals, 5)
	c.Assert(successor.Snapshot, qt.Not(qt.Equals), initial.Snapshot)
	c.Assert(successor.Fresh, qt.IsTrue)
	expectIndexedSnapshotFailure(t, ctx, indexed, initial.Snapshot, contract.CodeStaleGeneration, diskQueries...)
	current := f.s.manager.Status().Contexts[0].Identity
	c.Assert(current.BackendEpoch, qt.Equals, prior.BackendEpoch)
	c.Assert(current.Generation > prior.Generation, qt.IsTrue)
	c.Assert(query("textDocument/definition", 4), qt.DeepEquals, editorDefinition)
	if f.pool != nil {
		status := f.pool.Status()
		c.Assert(status, qt.HasLen, 1)
		c.Assert(status[0].Sessions, qt.Equals, 1)
	}

	// A changed registration must revoke access even before the old keeper is retired.
	registered, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registered, qt.HasLen, 1)
	config := registered[0].Config
	config.Name = "changed snapshot registration"
	_, err = f.s.registry.Update(ctx, registered[0].ID, registered[0].Revision, config)
	c.Assert(err, qt.IsNil)
	expectIndexedSnapshotFailure(t, ctx, indexed, successor.Snapshot, contract.CodeStaleGeneration,
		map[string]any{"operation": "definition", "uri": arguments["uri"], "byteOffset": offset})
}

func TestEditorSelectionRefusedWithoutBackend(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	server, client := net.Pipe()
	t.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
	done := make(chan struct{})
	go func() { defer close(done); defer s.closeConnection(server); s.handle(t.Context(), server) }()
	c.Assert(json.NewEncoder(client).Encode(Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: t.TempDir()}}), qt.IsNil)
	var response Response
	c.Assert(json.NewDecoder(client).Decode(&response), qt.IsNil)
	c.Assert(response.Error.Code, qt.Equals, contract.CodeUnsupportedBackend)
	<-done
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	_, err := s.Attach(t.Context(), bridge.Selection{EditorSession: "untrusted", Root: "/"}, "client")
	c.Assert(err, qt.IsNotNil)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}

func TestNativeEditorSurvivesDiskIdleEviction(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.IdleTTL = 30 * time.Millisecond
	limits.PollInterval = 10 * time.Millisecond
	f := newEditorFixture(t, ctx, limits)
	client, info, abortClient := openEditor(t, ctx, f, "retained editor", "Overlay")
	agent, closeAgent := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{EditorSession: info.Handle})
	disk, closeDisk := nativeClient(t, ctx, f.runtimeDir, f.root)
	c.Assert(nativeText(t, ctx, disk, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "DiskMarker")
	closeDisk()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for len(f.s.manager.Status().Contexts) > 0 {
		select {
		case <-ctx.Done():
			t.Fatal("disk context did not expire")
		case <-ticker.C:
		}
	}
	c.Assert(nativeText(t, ctx, agent, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "OverlayMarker")
	retained, err := f.s.editors.Lookup(info.Handle)
	c.Assert(err, qt.IsNil)
	c.Assert(retained.Identity, qt.DeepEquals, info.Identity)
	c.Assert(f.pool.Status(), qt.HasLen, 1)
	c.Assert(f.pool.Status()[0].Epoch, qt.Equals, info.Identity.BackendEpoch)
	diskAgain, closeAgain := nativeClient(t, ctx, f.runtimeDir, f.root)
	c.Assert(nativeText(t, ctx, diskAgain, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "DiskMarker")
	c.Assert(nativeText(t, ctx, agent, "go_search", map[string]any{"query": "Marker"}), qt.Contains, "OverlayMarker")
	closeAgain()
	closeAgent()
	c.Assert(client.Close(ctx), qt.IsNil)
	abortClient()
}
