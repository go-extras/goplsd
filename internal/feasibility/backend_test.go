package feasibility

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	stock "github.com/go-extras/goplsd/internal/backend"
)

const evidenceLimit = 4 << 20

type evidenceEvent struct {
	ElapsedMS int64           `json:"elapsed_ms"`
	Name      string          `json:"name"`
	Data      json.RawMessage `json:"data"`
}

type evidence struct {
	mu        sync.Mutex
	start     time.Time
	epoch     string
	root      string
	version   string
	source    string
	events    []evidenceEvent
	size      int
	truncated bool
}

func (e *evidence) record(name string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		data, err = json.Marshal(fmt.Sprintf("evidence marshal failure: %v", err))
		if err != nil {
			panic(err) // Encoding a string cannot fail.
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.size+len(data) > evidenceLimit {
		e.truncated = true
		return
	}
	e.events = append(e.events, evidenceEvent{time.Since(e.start).Milliseconds(), name, data})
	e.size += len(data)
}

func (e *evidence) sanitize(data []byte) []byte {
	text := string(data)
	for _, replacement := range []struct{ root, redacted string }{
		{keeperFileURI(e.root), "file://<ROOT>"},
		{e.root, "<ROOT>"},
		{filepath.ToSlash(e.root), "<ROOT>"},
	} {
		quoted, err := json.Marshal(replacement.root)
		if err != nil {
			panic(err)
		}
		text = strings.ReplaceAll(text, string(quoted[1:len(quoted)-1]), replacement.redacted)
		text = strings.ReplaceAll(text, replacement.root, replacement.redacted)
	}
	return []byte(text)
}

func (e *evidence) save(t *testing.T, logs map[string]*boundedLog) {
	t.Helper()
	for name, log := range logs {
		if log.Truncated() {
			t.Errorf("%s transcript exceeded the evidence limit", name)
		}
	}
	e.mu.Lock()
	truncated := e.truncated
	e.mu.Unlock()
	if truncated {
		t.Error("experiment evidence exceeded the evidence limit")
	}
	parent := os.Getenv("GOPLSD_TEST_ARTIFACTS")
	if parent == "" {
		parent = t.TempDir()
	}
	// #nosec G703 -- The caller selects the artifact directory; files are created in an owned new child directory.
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Errorf("create evidence directory: %v", err)
		return
	}
	dir, err := os.MkdirTemp(parent, "s02-"+e.epoch[:8]+"-")
	if err != nil {
		t.Errorf("create experiment evidence: %v", err)
		return
	}
	e.mu.Lock()
	report := struct {
		BackendEpoch      string          `json:"backend_epoch"`
		ConfiguredVersion string          `json:"configured_gopls_version"`
		Version           string          `json:"gopls_version"`
		Source            string          `json:"release_source_commit"`
		Platform          string          `json:"executed_platform"`
		Failed            bool            `json:"failed"`
		Truncated         bool            `json:"truncated"`
		Events            []evidenceEvent `json:"events"`
	}{
		BackendEpoch: e.epoch, ConfiguredVersion: os.Getenv("GOPLSD_TEST_GOPLS_VERSION"),
		Version: e.version, Source: e.source,
		Platform: runtime.GOOS + "/" + runtime.GOARCH, Failed: t.Failed(),
		Truncated: e.truncated, Events: e.events,
	}
	data, marshalErr := json.MarshalIndent(report, "", "  ")
	e.mu.Unlock()
	if marshalErr != nil {
		t.Errorf("encode evidence: %v", marshalErr)
		return
	}
	// #nosec G703 -- dir is the owned MkdirTemp child of the explicitly selected artifact directory.
	if err := os.WriteFile(filepath.Join(dir, "report.json"), e.sanitize(append(data, '\n')), 0o600); err != nil {
		t.Errorf("write evidence: %v", err)
	}
	for name, log := range logs {
		// #nosec G703 -- Names are fixture-owned constants, and dir is the owned MkdirTemp artifact directory.
		if err := os.WriteFile(filepath.Join(dir, name+".log"), e.sanitize([]byte(log.String())), 0o600); err != nil {
			t.Errorf("write %s log: %v", name, err)
		}
	}
	t.Logf("stock-gopls evidence: %s (epoch %s)", dir, e.epoch)
}

type boundedLog struct {
	mu        sync.Mutex
	data      bytes.Buffer
	truncated bool
}

func (b *boundedLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := evidenceLimit - b.data.Len()
	part := p
	if len(part) > remaining {
		part = part[:remaining]
		b.truncated = true
	}
	if _, err := b.data.Write(part); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (b *boundedLog) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

func (b *boundedLog) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

type workspaceFixture struct {
	base, a, b string
	env        []string
	goEnv      map[string]string
	before     map[string][32]byte
}

func fixture(t *testing.T, ctx context.Context, e *evidence) workspaceFixture {
	t.Helper()
	f := workspaceFixture{
		base: filepath.Join(e.root, "repository"),
		a:    filepath.Join(e.root, "worktree-a"),
		b:    filepath.Join(e.root, "worktree-b"),
	}
	f.goEnv = map[string]string{
		"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off",
		"GOFLAGS": "", "CGO_ENABLED": "0", "GOTELEMETRY": "off", "GOPACKAGESDRIVER": "off",
		"GOCACHE": filepath.Join(e.root, "go-cache"), "GOPATH": filepath.Join(e.root, "go-path"),
		"GOMODCACHE": filepath.Join(e.root, "go-modules"), "GOPLSCACHE": filepath.Join(e.root, "gopls-cache"),
		"XDG_CONFIG_HOME": filepath.Join(e.root, "config"), "XDG_CACHE_HOME": filepath.Join(e.root, "cache"),
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_TERMINAL_PROMPT": "0",
	}
	writeFixture(t, filepath.Join(e.root, "config", "go", "telemetry", "mode"), "off 2026-01-01\n")
	goPath := os.Getenv("GO")
	if goPath == "" {
		goPath = "go"
	}
	f.env = mergedEnvironment(f.goEnv)
	var goInfo map[string]string
	if err := json.Unmarshal(runFixture(t, ctx, f.env, e.root, goPath, "env", "-json", "GOROOT", "GOVERSION", "GOHOSTOS", "GOHOSTARCH"), &goInfo); err != nil {
		t.Fatalf("decode fixture Go environment: %v", err)
	}
	f.goEnv["GOROOT"] = goInfo["GOROOT"]
	f.goEnv["PATH"] = filepath.Join(goInfo["GOROOT"], "bin") + string(os.PathListSeparator) + os.Getenv("PATH")
	f.env = mergedEnvironment(f.goEnv)
	e.record("fixture_go", goInfo)
	e.record("fixture_environment", map[string]any{"offline_modules": true, "goenv": "off", "gowork": "off", "telemetry": "owned config mode off", "sdk_bin": filepath.Join(goInfo["GOROOT"], "bin")})
	runFixture(t, ctx, f.env, e.root, "git", "-c", "init.defaultBranch=base", "init", "-q", f.base)
	writeFixture(t, filepath.Join(f.base, "go.mod"), "module example.com/feasibility\n\ngo 1.26.0\n")
	writeFixture(t, filepath.Join(f.base, "api.go"), "// Package fixture is an isolated feasibility input.\npackage fixture\n\nfunc Shared() string { return \"base\" }\n")
	commitFixture(t, ctx, f, f.base, "base")
	for _, tree := range []struct{ branch, dir, marker string }{
		{"a", f.a, "Alpha"}, {"b", f.b, "Beta"},
	} {
		runFixture(t, ctx, f.env, f.base, "git", "worktree", "add", "-q", "-b", tree.branch, tree.dir, "HEAD")
		writeFixture(t, filepath.Join(tree.dir, "api.go"), fmt.Sprintf("// Package fixture is an isolated feasibility input.\npackage fixture\n\nfunc Worktree%sSentinel() string { return %q }\nfunc Shared() string { return %q }\n", tree.marker, tree.marker, tree.marker))
		writeFixture(t, filepath.Join(tree.dir, "use.go"), fmt.Sprintf("package fixture\n\nfunc Use() string { return Worktree%sSentinel() + Shared() }\n", tree.marker))
		if tree.branch == "a" {
			writeFixture(t, filepath.Join(tree.dir, "broken", "error.go"), "package broken\n\nvar Broken = missingAlphaSymbol\n")
		}
		commitFixture(t, ctx, f, tree.dir, tree.branch)
	}
	listing := runFixture(t, ctx, f.env, f.base, "git", "worktree", "list", "--porcelain", "-z")
	var checkouts []string
	for field := range strings.SplitSeq(string(listing), "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			checkouts = append(checkouts, path)
		}
	}
	if len(checkouts) != 3 {
		t.Fatalf("expected base plus two actual Git worktrees, got %q", checkouts)
	}
	modA, err := os.ReadFile(filepath.Join(f.a, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	modB, err := os.ReadFile(filepath.Join(f.b, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(modA, modB) {
		t.Fatal("fixture module files differ")
	}
	f.before = fixtureContents(t, f)
	e.record("git_worktrees", map[string]any{"paths": checkouts, "module": string(modA), "a_head": strings.TrimSpace(string(runFixture(t, ctx, f.env, f.a, "git", "rev-parse", "HEAD"))), "b_head": strings.TrimSpace(string(runFixture(t, ctx, f.env, f.b, "git", "rev-parse", "HEAD")))})
	return f
}

func mergedEnvironment(extra map[string]string) []string {
	var result []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if _, override := extra[name]; !override && !strings.HasPrefix(name, "GIT_") && name != "GOOS" && name != "GOARCH" && name != "GOEXPERIMENT" {
			result = append(result, entry)
		}
	}
	for name, value := range extra {
		result = append(result, name+"="+value)
	}
	return result
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runFixture(t *testing.T, ctx context.Context, env []string, dir, executable string, args ...string) []byte {
	t.Helper()
	// #nosec G204 G702 -- Only explicitly selected fixture tools and owned temporary paths are executed, without a shell.
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture command %s %q: %v\n%s", executable, args, err, output)
	}
	return output
}

func commitFixture(t *testing.T, ctx context.Context, f workspaceFixture, dir, message string) {
	t.Helper()
	runFixture(t, ctx, f.env, dir, "git", "add", ".")
	runFixture(t, ctx, f.env, dir, "git", "-c", "user.name=Feasibility Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "-m", message)
}

func fixtureContents(t *testing.T, f workspaceFixture) map[string][32]byte {
	t.Helper()
	result := make(map[string][32]byte)
	for _, dir := range []string{f.a, f.b} {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || entry.Name() == ".git" {
				return nil
			}
			relative, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			data, err := root.ReadFile(relative)
			if err != nil {
				return err
			}
			result[path] = sha256.Sum256(data)
			return nil
		})
		if closeErr := root.Close(); err != nil || closeErr != nil {
			t.Fatal(errors.Join(err, closeErr))
		}
	}
	return result
}

type backend struct {
	cmd          *exec.Cmd
	done         chan struct{}
	waitErr      error
	discoveryErr error
	log          *boundedLog
	lsp          string
	mcp          string
	debug        string
	logfile      string
	evidence     *evidence
	adapter      *stock.Adapter
	discovery    *stock.Discovery
	epoch        uint64
}

func (b *backend) discoverEndpoints(listeners []string) (bool, error) {
	endpoints, ready, err := b.discovery.Snapshot()
	if err != nil || !ready {
		return false, err
	}
	mcp, debug := strings.TrimPrefix(endpoints.MCP, "http://"), endpoints.Debug
	// Log writes and socket enumeration are independent startup observations.
	// Wait for both complete records to name owned listeners before treating
	// a third listener as LSP.
	if !slices.Contains(listeners, mcp) || !slices.Contains(listeners, debug) {
		return false, nil
	}
	var candidates []string
	for _, address := range listeners {
		if address != mcp && address != debug {
			candidates = append(candidates, address)
		}
	}
	if len(candidates) > 1 {
		return false, fmt.Errorf("ambiguous owned LSP listeners: %v", candidates)
	}
	if len(candidates) == 0 {
		return false, nil
	}
	b.lsp = candidates[0]
	b.mcp = "http://" + mcp
	b.debug = debug
	return true, nil
}

func startBackend(t *testing.T, ctx context.Context, executable string, f workspaceFixture, e *evidence) (*backend, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	identity, err := stock.InspectExecutable(ctx, executable, f.env)
	if err != nil {
		return nil, err
	}
	if err := validateBackendPin(identity.Release(), os.Getenv("GOPLSD_TEST_GOPLS_VERSION")); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.version, e.source = identity.Release().Version, identity.Release().SourceRevision
	e.mu.Unlock()
	e.record("backend_binary", map[string]any{"version": identity.Release().Version, "module_sum": identity.Release().ModuleSum, "sha256": identity.SHA256(), "release_source": identity.Release().SourceRevision, "inspection": "production backend.InspectExecutable; version and embedded build metadata verified"})
	epochHash := sha256.Sum256([]byte(e.epoch))
	epoch := binary.BigEndian.Uint64(epochHash[:8])
	if epoch == 0 {
		return nil, errors.New("fixture generated an invalid backend epoch")
	}
	adapter, err := stock.New(epoch, identity)
	if err != nil {
		return nil, err
	}
	b := &backend{
		done: make(chan struct{}), log: &boundedLog{}, evidence: e,
		lsp: "127.0.0.1:0", logfile: filepath.Join(e.root, "gopls.log"),
		adapter: adapter, discovery: adapter.Discovery(), epoch: epoch,
	}
	if err := identity.Verify(ctx, executable); err != nil {
		return nil, err
	}
	args := []string{"serve", "-listen=" + b.lsp, "-listen.timeout=2s", "-mcp.listen=127.0.0.1:0", "-debug=127.0.0.1:0", "-logfile=" + b.logfile}
	// #nosec G204 G702 -- This is the explicitly supplied, version-checked stock backend; arguments are controlled and no shell is used.
	b.cmd = exec.Command(executable, args...)
	b.cmd.Dir, b.cmd.Env = e.root, f.env
	ownedLogs := io.MultiWriter(b.log, adapter.StartupLog())
	b.cmd.Stdout, b.cmd.Stderr = ownedLogs, ownedLogs
	b.cmd.WaitDelay = 2 * time.Second
	configureBackendProcess(b.cmd)
	if err := b.cmd.Start(); err != nil {
		return nil, fmt.Errorf("start stock backend: %w", err)
	}
	e.record("backend_started", map[string]any{"epoch": e.epoch, "pid": b.cmd.Process.Pid, "argv": append([]string{executable}, args...)})
	go func() {
		b.waitErr = b.cmd.Wait()
		b.discoveryErr = b.discovery.Close()
		b.adapter.Retire()
		close(b.done)
	}()
	t.Cleanup(func() {
		select {
		case <-b.done:
		default:
			t.Error("backend required last-resort cleanup")
			if err := killBackendProcess(b.cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("last-resort owned backend kill: %v", err)
			}
			select {
			case <-b.done:
			case <-time.After(3 * time.Second):
				t.Error("owned backend Wait did not return after forced cleanup")
			}
		}
	})
	if err := adapter.ProcessStarted(); err != nil {
		return b, err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		listeners, err := ownedTCPListeners(b.cmd.Process.Pid)
		if err != nil {
			return b, fmt.Errorf("discover owned LSP listener: %w", err)
		}
		ready, err := b.discoverEndpoints(listeners)
		if err != nil {
			return b, err
		}
		if ready {
			e.record("endpoint_discovery", map[string]any{"lsp": b.lsp, "mcp": b.mcp, "debug": b.debug, "owned_listeners": listeners, "mcp_method": "exact owned startup log prefix", "lsp_method": "owned PID socket inode in Linux procfs; other two listeners excluded"})
			return b, nil
		}
		select {
		case <-ctx.Done():
			return b, fmt.Errorf("backend endpoint discovery: %w\n%s", ctx.Err(), b.log.String())
		case <-b.done:
			return b, fmt.Errorf("backend exited before discovery: %v\n%s", b.waitErr, b.log.String())
		case <-ticker.C:
		}
	}
}

func (b *backend) stop(ctx context.Context) error {
	select {
	case <-b.done:
		// Pinned stock gopls propagates jsonrpc2.ErrIdleTimeout through its CLI,
		// which prints this terminal message and exits with 2.
		// Preserve the raw exit result; no other nonzero exit is accepted.
		var exitErr *exec.ExitError
		expectedIdle := errors.As(b.waitErr, &exitErr) && exitErr.ExitCode() == 2 && strings.HasSuffix(strings.TrimSpace(b.log.String()), "gopls: timed out waiting for new connections")
		b.evidence.record("backend_wait", map[string]any{"pid": b.cmd.Process.Pid, "error": fmt.Sprint(b.waitErr), "forced": false, "expected_stock_idle_exit": expectedIdle, "discovery_error": fmt.Sprint(b.discoveryErr)})
		if expectedIdle {
			return b.discoveryErr
		}
		return errors.Join(b.waitErr, b.discoveryErr)
	case <-ctx.Done():
		killErr := killBackendProcess(b.cmd)
		select {
		case <-b.done:
			b.evidence.record("backend_wait", map[string]any{"pid": b.cmd.Process.Pid, "error": fmt.Sprint(b.waitErr), "forced": true})
		case <-time.After(3 * time.Second):
			b.evidence.record("backend_wait", map[string]any{"pid": b.cmd.Process.Pid, "error": "Wait did not return after forced cleanup", "forced": true})
		}
		return fmt.Errorf("backend did not exit after keepers closed: %w (kill: %v)", ctx.Err(), killErr)
	}
}

func ownedProcesses(pid int, executable string) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var result []int
	const procRoot = "/proc"
	for _, entry := range entries {
		id, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "stat"))
		if err != nil {
			continue // An unrelated process may exit while /proc is being read.
		}
		end := strings.LastIndex(string(data), ") ")
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(data)[end+2:])
		if len(fields) < 3 {
			continue
		}
		group, err := strconv.Atoi(fields[2])
		if err != nil || group != pid {
			continue
		}
		if executable == "" {
			result = append(result, id)
			continue
		}
		path, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(id), "exe"))
		if err == nil && path == executable {
			result = append(result, id)
		}
	}
	slices.Sort(result)
	return result, nil
}

// The stock LSP startup log preserves :0, so it cannot reveal the chosen port.
// Match listening sockets to descriptors of the owned process instead of
// reserving a port and introducing a close/rebind race. This Linux experiment
// does not claim that loopback listeners provide per-user authorization.
func ownedTCPListeners(pid int) ([]string, error) {
	const procRoot = "/proc"
	proc := filepath.Join(procRoot, strconv.Itoa(pid))
	entries, err := os.ReadDir(filepath.Join(proc, "fd"))
	if err != nil {
		return nil, err
	}
	inodes := make(map[string]bool)
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(proc, "fd", entry.Name()))
		if err != nil {
			continue // A startup descriptor may close during discovery.
		}
		if inode, ok := strings.CutPrefix(target, "socket:["); ok {
			inodes[strings.TrimSuffix(inode, "]")] = true
		}
	}
	// #nosec G304 -- This procfs path contains only the decimal PID of the owned backend.
	data, err := os.ReadFile(filepath.Join(proc, "net", "tcp"))
	if err != nil {
		return nil, err
	}
	var addresses []string
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" || !inodes[fields[9]] {
			continue
		}
		address, portHex, ok := strings.Cut(fields[1], ":")
		if !ok || address != "0100007F" {
			return nil, fmt.Errorf("owned TCP listener is not on the requested IPv4 loopback address: %q", fields[1])
		}
		port, err := strconv.ParseUint(portHex, 16, 16)
		if err != nil {
			return nil, err
		}
		addresses = append(addresses, net.JoinHostPort("127.0.0.1", strconv.FormatUint(port, 10)))
	}
	slices.Sort(addresses)
	return addresses, nil
}

func assertListenerClosed(t *testing.T, network, address string) bool {
	t.Helper()
	// #nosec G704 -- These probes target only loopback listeners discovered from the explicitly owned fixture process.
	conn, err := net.DialTimeout(network, address, time.Second)
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Errorf("close unexpected live listener: %v", closeErr)
		}
		t.Errorf("owned listener is still live: %s %s", network, address)
		return false
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("listener closure was not proven by connection refusal: %s %s: %v", network, address, err)
		return false
	}
	return true
}

func newEvidence(root string) *evidence {
	return &evidence{start: time.Now(), epoch: rand.Text(), root: root}
}
