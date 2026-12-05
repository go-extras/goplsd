package service

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
)

type capturingFactory struct {
	poolFactory
	mu       sync.Mutex
	sessions map[string]*poolSession
}

func (f *capturingFactory) Open(ctx context.Context, spec manager.Spec, generation uint64, subscriptions *watch.Set) (manager.Session, error) {
	session, err := f.poolFactory.Open(ctx, spec, generation, subscriptions)
	if err == nil {
		typed, ok := session.(*poolSession)
		if !ok {
			return nil, errors.New("unexpected native session")
		}
		f.mu.Lock()
		f.sessions[spec.ContextID] = typed
		f.mu.Unlock()
	}
	return session, err
}

// TestNativeSharedWorktrees is a release gate, not a unit fixture. The opt-in
// variable selects the explicitly built pinned private backend; CI runs it on
// native operating systems where pathname socket and ACL behavior is real.
func TestNativeSharedWorktrees(t *testing.T) {
	backendPath := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if backendPath == "" {
		t.Skip("set GOPLSD_TEST_PRIVATE_GOPLS to run the native private-service release gate")
	}
	for _, test := range []struct {
		name            string
		nested, ignored bool
	}{{"sibling", false, false}, {"nested ignored", true, true}, {"nested visible", true, false}} {
		t.Run(test.name, func(t *testing.T) { nativeWorktreeCase(t, backendPath, test.nested, test.ignored) })
	}
}

func nativeWorktreeCase(t *testing.T, backendPath string, nested, ignored bool) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	base := t.TempDir()
	parent := filepath.Join(base, "main")
	child := filepath.Join(base, "child")
	if nested {
		child = filepath.Join(parent, ".worktrees", "child")
		if !ignored {
			child = filepath.Join(parent, "worktrees", "child")
		}
	}
	c.Assert(os.MkdirAll(parent, 0o700), qt.IsNil)
	gitRun(t, ctx, parent, "init", "-q")
	writeFixture(t, parent, "Alpha")
	if ignored {
		c.Assert(os.WriteFile(filepath.Join(parent, ".gitignore"), []byte(".worktrees/\n"), 0o600), qt.IsNil)
	}
	gitRun(t, ctx, parent, "add", ".")
	gitRun(t, ctx, parent, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
	gitRun(t, ctx, parent, "worktree", "add", "-q", "-b", "child", child)
	writeFixture(t, child, "Beta")
	runtimeParent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	// Prepare creates the missing leaf with native owner-only permissions.
	// Keep it short enough for macOS and Windows pathname socket limits.
	runtimeDir := filepath.Join(runtimeParent, "gd-"+rand.Text()[:12])
	_, err = os.Lstat(runtimeDir)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(runtimeDir), qt.IsNil) })
	pool, err := supervisor.New(supervisor.Options{RuntimeDir: runtimeDir, Executable: backendPath, Manifest: backendPath + ".manifest.json", MaxBackends: 2})
	c.Assert(err, qt.IsNil)
	factory := &capturingFactory{poolFactory: poolFactory{pool: pool}, sessions: make(map[string]*poolSession)}
	limits := manager.DefaultOptions()
	limits.RequestTimeout = 60 * time.Second
	limits.InitializationTimeout = 60 * time.Second
	limits.PollInterval = time.Hour
	s, err := New(Config{RuntimeDir: runtimeDir, ConfigDir: filepath.Join(base, "config"), Go: testGo(t), Environment: os.Environ(), BackendIdentity: pool.Identity(), Limits: limits, Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}, factory)
	c.Assert(err, qt.IsNil)
	serveCtx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)
	go func() { served <- s.Serve(serveCtx) }()
	t.Cleanup(func() {
		stop()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer closeCancel()
		c.Check(s.Close(closeCtx), qt.IsNil)
		c.Check(pool.Close(closeCtx), qt.IsNil)
		select {
		case err := <-served:
			c.Check(err, qt.IsNil)
		case <-closeCtx.Done():
			t.Error("service did not stop")
		}
	})
	waitService(t, ctx, runtimeDir)
	registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: parent, Discovery: "git"}})
	c.Assert(registration.Error, qt.IsNil)
	c.Assert(pool.Status(), qt.HasLen, 0)
	c.Assert(s.manager.Status().Contexts, qt.HasLen, 0)
	one, closeOne := nativeClient(t, ctx, runtimeDir, parent)
	parentWorkspace := nativeText(t, ctx, one, "go_workspace", map[string]any{})
	parentSearch := nativeText(t, ctx, one, "go_search", map[string]any{"query": "Worktree"})
	c.Assert(parentSearch, qt.Contains, "WorktreeAlphaSentinel")
	c.Assert(parentSearch, qt.Not(qt.Contains), "WorktreeBetaSentinel")
	two, closeTwo := nativeClient(t, ctx, runtimeDir, child)
	childSearch := nativeText(t, ctx, two, "go_search", map[string]any{"query": "Worktree"})
	c.Assert(childSearch, qt.Contains, "WorktreeBetaSentinel")
	c.Assert(childSearch, qt.Not(qt.Contains), "WorktreeAlphaSentinel")
	c.Assert(nativeText(t, ctx, one, "go_workspace", map[string]any{}), qt.Equals, parentWorkspace)
	c.Assert(pool.Status(), qt.HasLen, 1)
	c.Assert(pool.Status()[0].Sessions, qt.Equals, 2)
	for _, test := range []struct {
		session                 *mcp.ClientSession
		root, sentinel, foreign string
	}{{one, parent, "Alpha", "Beta"}, {two, child, "Beta", "Alpha"}} {
		api := nativeText(t, ctx, test.session, "go_package_api", map[string]any{"packagePaths": []string{"example.com/m1fixture"}})
		c.Assert(api, qt.Contains, "Worktree"+test.sentinel+"Sentinel")
		c.Assert(api, qt.Not(qt.Contains), "Worktree"+test.foreign+"Sentinel")
		fileContext := nativeText(t, ctx, test.session, "go_file_context", map[string]any{"file": filepath.Join(test.root, "use.go")})
		c.Assert(fileContext, qt.Contains, "Worktree"+test.sentinel+"Sentinel")
		references := nativeText(t, ctx, test.session, "go_symbol_references", map[string]any{"file": filepath.Join(test.root, "api.go"), "symbol": "Shared"})
		c.Assert(references, qt.Contains, "api.go")
		c.Assert(references, qt.Contains, "use.go")
		before, err := os.ReadFile(filepath.Join(test.root, "api.go"))
		c.Assert(err, qt.IsNil)
		rename := nativeText(t, ctx, test.session, "go_rename_symbol", map[string]any{"file": filepath.Join(test.root, "api.go"), "symbol": "Shared", "new_name": "Renamed" + test.sentinel})
		c.Assert(rename, qt.Contains, "Renamed"+test.sentinel)
		after, err := os.ReadFile(filepath.Join(test.root, "api.go"))
		c.Assert(err, qt.IsNil)
		c.Assert(string(after), qt.Equals, string(before))
		c.Assert(nativeText(t, ctx, test.session, "go_diagnostics", map[string]any{}), qt.Contains, "No diagnostics")
	}
	resolved, err := s.resolve(ctx, bridge.Selection{Root: parent})
	c.Assert(err, qt.IsNil)
	factory.mu.Lock()
	captured := factory.sessions[resolved.ID]
	factory.mu.Unlock()
	c.Assert(captured, qt.IsNotNil)
	direct, err := captured.OpenMCP(ctx)
	c.Assert(err, qt.IsNil)
	nativeTools, err := direct.ListTools(ctx, &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	bridgedTools, err := one.ListTools(ctx, &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	nativeData, err := json.Marshal(nativeTools.Tools)
	c.Assert(err, qt.IsNil)
	bridgedData, err := json.Marshal(bridgedTools.Tools)
	c.Assert(err, qt.IsNil)
	c.Assert(string(bridgedData), qt.Equals, string(nativeData))
	nativeResult, err := direct.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Worktree"}})
	c.Assert(err, qt.IsNil)
	c.Assert(contentText(nativeResult), qt.Equals, nativeText(t, ctx, one, "go_search", map[string]any{"query": "Worktree"}))
	c.Assert(one.InitializeResult().Instructions, qt.Equals, direct.InitializeResult().Instructions)
	c.Assert(direct.Close(), qt.IsNil)
	closeOne()
	c.Assert(nativeText(t, ctx, two, "go_search", map[string]any{"query": "Worktree"}), qt.Contains, "WorktreeBetaSentinel")
	childResolved, err := s.resolve(ctx, bridge.Selection{Root: child})
	c.Assert(err, qt.IsNil)
	factory.mu.Lock()
	childKeeper := factory.sessions[childResolved.ID]
	factory.mu.Unlock()
	c.Assert(childKeeper, qt.IsNotNil)
	childIdentity := childKeeper.Identity()
	// An ordinary saved edit must update only this worktree and must not require
	// replacing either the shared backend process or its native keeper.
	writeFixtureSources(t, child, "Zeta")
	c.Assert(nativeText(t, ctx, two, "go_search", map[string]any{"query": "Worktree"}), qt.Contains, "WorktreeZetaSentinel")
	factory.mu.Lock()
	refreshedKeeper := factory.sessions[childResolved.ID]
	factory.mu.Unlock()
	c.Assert(refreshedKeeper, qt.Equals, childKeeper)
	c.Assert(refreshedKeeper.Identity().Generation > childIdentity.Generation, qt.IsTrue)
	retainedGeneration := refreshedKeeper.Identity().Generation
	c.Assert(os.WriteFile(filepath.Join(child, "added.go"), []byte("package fixture\n\nfunc AddedAfterAttach() {}\n"), 0o600), qt.IsNil)
	c.Assert(nativeText(t, ctx, two, "go_search", map[string]any{"query": "AddedAfterAttach"}), qt.Contains, "AddedAfterAttach")
	factory.mu.Lock()
	addedFileKeeper := factory.sessions[childResolved.ID]
	factory.mu.Unlock()
	c.Assert(addedFileKeeper, qt.Equals, childKeeper)
	c.Assert(addedFileKeeper.Identity().Generation > retainedGeneration, qt.IsTrue)
	// Dependency and workspace configuration changes retain the conservative
	// full-rebuild path even when the source-only fast path is available.
	c.Assert(os.WriteFile(filepath.Join(child, "go.sum"), nil, 0o600), qt.IsNil)
	c.Assert(nativeText(t, ctx, two, "go_search", map[string]any{"query": "Worktree"}), qt.Contains, "WorktreeZetaSentinel")
	factory.mu.Lock()
	configuredKeeper := factory.sessions[childResolved.ID]
	factory.mu.Unlock()
	c.Assert(configuredKeeper, qt.Not(qt.Equals), childKeeper)
	c.Assert(configuredKeeper.Identity().Generation > refreshedKeeper.Identity().Generation, qt.IsTrue)
	closeTwo()
	// An old context ID cannot attach to a newly created checkout at the same path.
	old, err := s.resolve(ctx, bridge.Selection{Root: child})
	c.Assert(err, qt.IsNil)
	gitRun(t, ctx, parent, "worktree", "remove", "--force", child)
	gitRun(t, ctx, parent, "worktree", "add", "-q", child, "child")
	writeFixture(t, child, "Delta")
	_, err = s.resolve(ctx, bridge.Selection{ContextID: old.ID})
	c.Assert(err, qt.IsNotNil)
	three, closeThree := nativeClient(t, ctx, runtimeDir, child)
	c.Assert(nativeText(t, ctx, three, "go_search", map[string]any{"query": "Worktree"}), qt.Contains, "WorktreeDeltaSentinel")
	closeThree()
	waitReleasedClients(t, ctx, s)
}

func waitReleasedClients(t *testing.T, parent context.Context, s *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		status := s.manager.Status()
		idle := status.Active == 0 && status.Pending == 0 && status.Deliveries == 0
		for _, entry := range status.Contexts {
			idle = idle && entry.Active == 0 && entry.Clients == 0
		}
		if idle {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("server did not release disconnected clients: %+v", status)
		case <-ticker.C:
		}
	}
}

func gitRun(t *testing.T, ctx context.Context, directory string, args ...string) {
	t.Helper()
	// #nosec G204 G702 -- Fixed Git fixture operations run without a shell in this test's owned temporary repository.
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	qt.New(t).Assert(err, qt.IsNil, qt.Commentf("git output: %s", output))
}
func writeFixture(t *testing.T, root, sentinel string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/m1fixture\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	writeFixtureSources(t, root, sentinel)
}

func writeFixtureSources(t *testing.T, root, sentinel string) {
	t.Helper()
	c := qt.New(t)
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte("package fixture\n\ntype Shared struct{}\nfunc Worktree"+sentinel+"Sentinel() Shared { return Shared{} }\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "use.go"), []byte("package fixture\n\nvar Value = Worktree"+sentinel+"Sentinel()\nfunc Use(value Shared) Shared { return value }\n"), 0o600), qt.IsNil)
}
func waitService(t *testing.T, ctx context.Context, runtimeDir string) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := Dial(ctx, runtimeDir)
		if err == nil {
			qt.New(t).Assert(conn.Close(), qt.IsNil)
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("service socket did not become available")
		case <-ticker.C:
		}
	}
}
func nativeClient(t *testing.T, ctx context.Context, runtimeDir, root string) (*mcp.ClientSession, func()) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, runtimeDir)
	c.Assert(err, qt.IsNil)
	data, err := json.Marshal(Request{Version: 1, Operation: "mcp", Selection: bridge.Selection{Root: root}})
	c.Assert(err, qt.IsNil)
	_, err = conn.Write(append(data, '\n'))
	c.Assert(err, qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadSlice('\n')
	c.Assert(err, qt.IsNil)
	var acknowledgement Response
	c.Assert(json.Unmarshal(line, &acknowledgement), qt.IsNil)
	c.Assert(acknowledgement.Error, qt.IsNil)
	client := mcp.NewClient(&mcp.Implementation{Name: "native-integration", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(ctx, bridge.NewTransport(conn, reader), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	closeClient := ownFixtureCleanup(t, func() { c.Check(session.Close(), qt.IsNil) })
	return session, closeClient
}
func nativeText(t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	c := qt.New(t)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse, qt.Commentf("tool %s: %s", name, contentText(result)))
	return contentText(result)
}
func contentText(result *mcp.CallToolResult) string {
	var text strings.Builder
	for _, content := range result.Content {
		if value, ok := content.(*mcp.TextContent); ok {
			text.WriteString(value.Text)
		}
	}
	return text.String()
}
