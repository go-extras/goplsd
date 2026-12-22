package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/testdir"
)

func privateFixture(t *testing.T) (*Pool, string, []string, string) {
	t.Helper()
	executable := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if executable == "" {
		t.Skip("set GOPLSD_TEST_PRIVATE_GOPLS to the qualified private backend")
	}
	_, random, err := randomMaterial()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(parent, "gpd-"+random[:12])
	if err := localipc.Prepare(runtimeDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testdir.Remove(runtimeDir); err != nil {
			t.Error(err)
		}
	})
	probe, err := net.Listen("unix", filepath.Join(runtimeDir, "probe.sock"))
	if err != nil {
		if (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EAFNOSUPPORT)) && os.Getenv("GOPLSD_REQUIRE_PRIVATE_IPC") != "1" {
			t.Skip("executor forbids AF_UNIX; native CI must execute private runtime")
		}
		t.Fatal(err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	goExecutable := fixtureGoExecutable(t)
	// Supervisor inputs come from the resolver's canonical paths. Keep alias
	// acceptance coverage in the service fixture, which exercises that layer.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := New(Options{RuntimeDir: runtimeDir, Executable: executable, Manifest: executable + ".manifest.json", MaxBackends: 2})
	if err != nil {
		t.Fatal("qualify private backend", err, unwrap(err))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := pool.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/privatefixture\n\ngo 1.26.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package privatefixture\nfunc PrivateFixtureSymbol() string { return \"fixture\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := append([]string(nil), os.Environ()...)
	for key, value := range map[string]string{"PATH": filepath.Dir(goExecutable) + string(os.PathListSeparator) + os.Getenv("PATH"), "GOTOOLCHAIN": "local", "GOENV": "off", "GOWORK": "off", "GOPROXY": "off", "GOSUMDB": "off", "GOTELEMETRY": "off"} {
		environment = setEnv(environment, key, value)
	}
	return pool, root, environment, goExecutable
}

func unwrap(err error) error {
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		causes := append([]error(nil), wrapped.Unwrap()...)
		for i, cause := range causes {
			causes[i] = unwrap(cause)
		}
		return errors.Join(causes...)
	case interface{ Unwrap() error }:
		return unwrap(wrapped.Unwrap())
	default:
		return err
	}
}

func setEnv(environment []string, key, value string) []string {
	result := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		if !strings.HasPrefix(item, key+"=") {
			result = append(result, item)
		}
	}
	return append(result, key+"="+value)
}

func fixtureSpec(root string, environment []string, goExecutable string, index int) SessionSpec {
	return SessionSpec{Identity: contract.Identity{ContextID: fmt.Sprintf("fixture-%d", index), Generation: 1}, ShardKey: "fixture-shard", Root: root, Roots: []string{root}, ReadRoots: []string{root}, Environment: environment, LaunchEnvironment: environment, GoExecutable: goExecutable}
}

func TestPrivateBackendIsolationLifecycle(t *testing.T) {
	pool, root, environment, goExecutable := privateFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	const count = 6
	var wg sync.WaitGroup
	sessions := make([]*Session, count)
	openErrors := make([]error, count)
	for i := range count {
		wg.Go(func() { sessions[i], openErrors[i] = pool.Open(ctx, fixtureSpec(root, environment, goExecutable, i)) })
	}
	wg.Wait()
	for i, err := range openErrors {
		if err != nil {
			t.Fatalf("open %d: %v (%v)", i, err, unwrap(err))
		}
	}
	epoch := sessions[0].Identity().BackendEpoch
	for _, session := range sessions {
		if session.Identity().BackendEpoch != epoch {
			t.Fatal("concurrent callers launched duplicate processes")
		}
	}
	status := pool.Status()
	if len(status) != 1 || status[0].State != "ready" || status[0].Sessions != count {
		t.Fatalf("status %+v", status)
	}
	if err := sessions[0].Barrier(ctx); err != nil {
		t.Fatal("initial load barrier", err, unwrap(err))
	}
	proc := sessions[0].process
	endpoints, err := proc.adapter.Discovery().Endpoints(ctx)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := endpoints.MCP + "/sessions/" + sessions[0].keeper.Handle().SessionID
	// This verifies authentication, not response latency. Keep the request
	// bounded without turning a loaded native runner into a one-second
	// performance gate.
	client := &http.Client{Timeout: 10 * time.Second}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		request, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 1024))
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil || response.StatusCode != http.StatusUnauthorized || strings.Contains(string(body), "credential") {
			t.Fatalf("raw %s status=%d body=%q read=%v close=%v", method, response.StatusCode, body, readErr, closeErr)
		}
	}
	first, err := sessions[0].OpenMCP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := sessions[0].OpenMCP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := second.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "PrivateFixtureSymbol"}})
	if err != nil || result.IsError {
		t.Fatalf("independent native client after sibling close: %v %+v", err, result)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	// A failed keeper must retire its handle and release session accounting
	// without relying on manager refresh to call Close on an already-done lease.
	retired := sessions[0].keeper.Handle()
	sessions[0].abort()
	select {
	case <-sessions[0].Done():
	case <-ctx.Done():
		t.Fatal("keeper-only failure did not finish", ctx.Err())
	}
	requireCode(t, proc.adapter.Check(ctx, retired), contract.CodeStaleGeneration)
	if status := pool.Status(); len(status) != 1 || status[0].Sessions != count-1 || status[0].State != "ready" {
		t.Fatalf("keeper-only failure retained ownership or disturbed siblings: %+v", status)
	}
	reopened, err := pool.Open(ctx, fixtureSpec(root, environment, goExecutable, 100))
	if err != nil {
		t.Fatal("replacement keeper", err, unwrap(err))
	}
	if reopened.Identity().BackendEpoch != epoch || pool.Status()[0].Sessions != count {
		t.Fatal("replacement keeper failed to reuse the healthy shard without stale accounting")
	}
	sessions = append(sessions, reopened)
	oldIdentity := pool.Identity()
	if err := pool.Upgrade(ctx, "/nonexistent/private-gopls", "/nonexistent/private-gopls.manifest.json"); err == nil {
		t.Fatal("missing replacement accepted")
	}
	if pool.Identity() != oldIdentity || pool.Status()[0].State != "ready" {
		t.Fatal("failed qualification changed running backend")
	}
	if err := pool.Restart(ctx, "fixture-shard"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(proc.dir); !errorsIsNotExist(err) {
		t.Fatalf("runtime credentials survived shutdown: %v", err)
	}
	for _, session := range sessions {
		select {
		case <-session.Done():
		default:
			t.Fatal("old keeper survived restart")
		}
	}
	replacement, err := pool.Open(ctx, fixtureSpec(root, environment, goExecutable, 99))
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	if replacement.Identity().BackendEpoch == epoch {
		t.Fatal("backend epoch reused after restart")
	}
	// Simulate abrupt supervisor lifetime loss without a PID lookup/signal.
	if err := replacement.process.owner.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-replacement.process.done:
	case <-ctx.Done():
		t.Fatal("private backend outlived owner pipe")
	}
}

func errorsIsNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }
