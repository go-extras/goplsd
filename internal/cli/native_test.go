package cli_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/testdir"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/version"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeCLIStdio(t *testing.T) {
	backend := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if backend == "" {
		t.Skip("native private backend not selected")
	}
	runCLIStdio(t, []string{"--backend", backend, "--backend-manifest", backend + ".manifest.json"})
}

// The standalone package must serve MCP and LSP without a backend executable.
func TestEngineCLIStdio(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("PATH", os.Getenv("PATH"))
		runCLIStdio(t, nil)
	})
	t.Run("isolated", func(t *testing.T) {
		t.Setenv("PATH", os.Getenv("PATH")) // serve --engine changes the process PATH
		runCLIStdio(t, []string{"--share-packages=false"})
	})
	t.Run("shared", func(t *testing.T) {
		t.Setenv("PATH", os.Getenv("PATH"))
		runCLIStdio(t, []string{"--engine", "--share-packages"})
	})
	t.Run("restart", func(t *testing.T) {
		t.Setenv("PATH", os.Getenv("PATH"))
		exerciseServiceRestart(t)
	})
}

func runCLIStdio(t *testing.T, backendArgs []string) {
	t.Helper()
	c := qt.New(t)
	// All steps together took 110 seconds on a slow Windows runner. The deadline
	// ends a command, which then only has exit status 1.
	end := time.Now().Add(5 * time.Minute)
	if limit, ok := t.Deadline(); ok && limit.Add(-10*time.Second).Before(end) {
		end = limit.Add(-10 * time.Second)
	}
	ctx, cancel := context.WithDeadline(t.Context(), end)
	defer cancel()
	defer func() { c.Check(ctx.Err(), qt.IsNil, qt.Commentf("the steps together ran out of time")) }()
	runtimeDir := cliRuntimeDir(t)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte("package fixture\nfunc CLISentinel() {}\n"), 0o600), qt.IsNil)
	goPath := cliGo(t)
	seedNativeCLIModuleCache(t, ctx, goPath, root)
	serveCLI(t, ctx, runtimeDir, filepath.Join(t.TempDir(), "config"), goPath, backendArgs...)
	invoke := func(args ...string) string {
		t.Helper()
		var stdout, stderr strings.Builder
		args = append(args, "--runtime-dir", runtimeDir, "--json")
		code := runNativeCLI(ctx, args, strings.NewReader(""), &stdout, &stderr, version.Info{})
		c.Assert(code, qt.Equals, 0, qt.Commentf("CLI %s: stdout=%s stderr=%s", args[0], stdout.String(), stderr.String()))
		c.Assert(json.Valid([]byte(stdout.String())), qt.IsTrue)
		return stdout.String()
	}
	invoke("project", "add", "--root", root, "--discovery", "none")
	var cold struct {
		Result struct {
			Manager manager.Status `json:"manager"`
		} `json:"result"`
	}
	c.Assert(json.Unmarshal([]byte(invoke("status")), &cold), qt.IsNil)
	c.Assert(cold.Result.Manager.Contexts, qt.HasLen, 0)
	invoke("doctor", "--root", root)
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	var wire, clientErrors strings.Builder
	clientDone := make(chan int, 1)
	go func() {
		code := runNativeCLI(ctx, []string{"mcp", "--runtime-dir", runtimeDir, "--root", root}, inputReader, io.MultiWriter(outputWriter, &wire), &clientErrors, version.Info{})
		closeErr := outputWriter.Close()
		if closeErr != nil {
			code = 1
		}
		clientDone <- code
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "CLI-integration", Version: "1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: outputReader, Writer: inputWriter, MaxLineLength: 4 << 20}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	listed, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	c.Assert(err, qt.IsNil)
	c.Assert(len(listed.Tools) > 0, qt.IsTrue)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "CLISentinel"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	data, err := json.Marshal(result.Content)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "CLISentinel")
	// Run the documented editor command through the same selected executable,
	// including stdio forwarding and session-only shutdown. Direct broker LSP
	// tests cannot detect a broken shipped launcher or stdout contamination.
	exerciseNativeEditorCLI(t, ctx, runtimeDir, root)
	if !slices.Contains(backendArgs, "--backend") {
		var status struct {
			Result struct {
				Manager          manager.Status `json:"manager"`
				BackendProcesses struct {
					Engine   string           `json:"engine"`
					Sessions map[string]int64 `json:"sessions"`
				} `json:"backendProcesses"`
			} `json:"result"`
		}
		c.Assert(json.Unmarshal([]byte(invoke("status")), &status), qt.IsNil)
		want := manager.DefaultOptions()
		if !slices.Contains(backendArgs, "--share-packages=false") {
			want = manager.SharedOptions()
		}
		c.Assert(status.Result.Manager.Limits.MaxContexts, qt.Equals, want.MaxContexts)
		c.Assert(status.Result.Manager.Limits.MaxInitializations, qt.Equals, want.MaxInitializations)
		backend := status.Result.BackendProcesses
		c.Assert(backend.Engine, qt.Equals, "embedded")
		c.Assert(backend.Sessions["opened"] > 0, qt.IsTrue)
		c.Assert(backend.Sessions["editors"] > 0, qt.IsTrue)
	}
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Sentinel"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	data, err = json.Marshal(result.Content)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "CLISentinel")
	c.Assert(string(data), qt.Not(qt.Contains), "EditorCLISentinel")
	denied, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_vulncheck", Arguments: map[string]any{}})
	c.Assert(err, qt.IsNil)
	c.Assert(denied.IsError, qt.IsTrue)
	c.Assert(session.Close(), qt.IsNil)
	select {
	case code := <-clientDone:
		c.Assert(code, qt.Equals, 0, qt.Commentf("MCP CLI: %s", clientErrors.String()))
	case <-ctx.Done():
		t.Fatal("stdio launcher did not stop")
	}
	c.Assert(inputReader.Close(), qt.IsNil)
	for line := range strings.SplitSeq(strings.TrimSpace(wire.String()), "\n") {
		c.Assert(json.Valid([]byte(line)), qt.IsTrue)
	}
	invoke("support")
	if len(backendArgs) == 0 {
		t.Run("automatic", func(t *testing.T) {
			exerciseAutomaticCLI(t, ctx, runtimeDir, goPath)
		})
		t.Run("worktrees", func(t *testing.T) {
			exerciseAutomaticLSP(t, ctx, runtimeDir)
		})
		t.Run("query", func(t *testing.T) {
			exerciseQuery(t, ctx, runtimeDir, root)
		})
	}
}

// exerciseQuery asks as an agent does in its shell.
func exerciseQuery(t *testing.T, ctx context.Context, runtimeDir, root string) {
	c := qt.New(t)
	query := func(args ...string) (code int, stdout, stderr string) {
		var out, problems strings.Builder
		code = runNativeCLI(ctx, append([]string{"query", "--runtime-dir", runtimeDir}, args...), strings.NewReader(""), &out, &problems, version.Info{})
		return code, out.String(), problems.String()
	}
	code, stdout, stderr := query("-C", root, "CLISentinel", "api.go:2")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(strings.Count(stdout, "func CLISentinel() {}"), qt.Equals, 2, qt.Commentf(stdout))
	c.Assert(stdout, qt.Not(qt.Contains), "PARTIAL")
	c.Assert(stderr, qt.Equals, "")
	code, stdout, stderr = query("CLISentinel", "--refs", "-C", root)
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "api.go")
	code, stdout, stderr = query("-C", root, "NoSentinel")
	c.Assert(code, qt.Equals, 1)
	c.Assert(stdout, qt.Equals, "")
	c.Assert(stderr, qt.Contains, "NoSentinel")
	c.Assert(stderr, qt.Contains, "-C sets dir")
	code, stdout, stderr = query("-C", root)
	c.Assert(code, qt.Equals, 2)
	c.Assert(stdout, qt.Equals, "")
	c.Assert(stderr, qt.Contains, "goplsd query --help")

	// Nobody has registered this module. A failed question leaves the partial
	// answer of another one.
	repository := newGitFixture(t)
	fresh := repository.root
	c.Assert(os.Mkdir(filepath.Join(fresh, "store"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fresh, "go.mod"), []byte("module example.com/fresh\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fresh, "store", "store.go"), []byte("package store\n\n// Open opens it.\nfunc Open() {}\n"), 0o600), qt.IsNil)
	repository.git("add", ".")
	repository.git("commit", "-q", "-m", "one")
	code, stdout, stderr = query("-C", fresh, "store.go:Open", "./store", "Nothing")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "// Open opens it.")
	c.Assert(stdout, qt.Contains, "Nothing")
	c.Assert(stderr, qt.Equals, "")

	// The directory of a package decides between equal names.
	c.Assert(os.Mkdir(filepath.Join(fresh, "cache"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fresh, "cache", "cache.go"), []byte("package cache\n\nimport \"example.com/fresh/store\"\n\n// Open uses the store.\nfunc Open() { store.Open() }\n"), 0o600), qt.IsNil)
	code, stdout, stderr = query("-C", fresh, "./cache:Open")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "// Open uses the store.")
	c.Assert(stdout, qt.Not(qt.Contains), "// Open opens it.")
	code, stdout, stderr = query("-C", fresh, "--refs", "./store:Open")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "store.Open()")

	// Agents also use the names of the tool, and a flag of the go command.
	code, stdout, stderr = query("-C", fresh, "-tags", "integration", "--show", "callers", "store:Open", "./absent")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "cache/cache.go:6")
	c.Assert(stdout, qt.Contains, "absent` does not exist.")
	c.Assert(stderr, qt.Contains, "--tags has no effect")

	// The new file is not in the index yet.
	code, stdout, stderr = query("-C", fresh, "--changed", "HEAD", "--callees", "--errors")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "\n\tnew cache.go:5-6 func Open()\n")
	c.Assert(stdout, qt.Contains, "callees of Open\n")
	c.Assert(stdout, qt.Contains, "store.Open")
	c.Assert(stdout, qt.Contains, "No diagnostics.")
	c.Assert(stdout, qt.Not(qt.Contains), "(failed)")

	source := "package store\n\nfunc first() { second() }\n\nfunc second() { first() }\n\n" + strings.Repeat("func _() {} // Many of these are more than an agent sees.\n", 1000)
	c.Assert(os.WriteFile(filepath.Join(fresh, "store", "long.go"), []byte(source), 0o600), qt.IsNil)
	code, stdout, stderr = query("-C", fresh, "--callers", "long.go:3-5")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Contains, "long.go:5")
	c.Assert(stdout, qt.Contains, "long.go:3")
	c.Assert(stderr, qt.Equals, "")
	code, stdout, stderr = query("-C", fresh, "long.go:7-1000")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(len(stdout) < 30_000, qt.IsTrue)
	c.Assert(stderr, qt.Contains, "The answer is long, so a part of it is cut.")
}

func cliRuntimeDir(t *testing.T) string {
	t.Helper()
	c := qt.New(t)
	runtimeParent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	// Prepare creates the missing leaf with native owner-only permissions.
	// Keep it short enough for macOS and Windows pathname socket limits.
	runtimeDir := filepath.Join(runtimeParent, "gdc-"+rand.Text()[:12])
	_, err = os.Lstat(runtimeDir)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	return runtimeDir
}

func cliGo(t *testing.T) string {
	t.Helper()
	if goPath := os.Getenv("GO"); goPath != "" {
		return goPath
	}
	goPath, err := exec.LookPath("go")
	qt.New(t).Assert(err, qt.IsNil)
	return goPath
}

// serveCLI starts a service and returns a function that stops it. Cleanup stops
// it as well.
func serveCLI(t *testing.T, ctx context.Context, runtimeDir, configDir, goPath string, backendArgs ...string) func() {
	t.Helper()
	c := qt.New(t)
	// Cleanup stops the packaged daemon through the authenticated broker
	// command. The test deadline must not kill that process before cleanup.
	serveCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	var serveErrors strings.Builder
	serveDone := make(chan struct{})
	serveCode := 0
	go func() {
		serveCode = runNativeCLI(serveCtx, append([]string{"serve", "--runtime-dir", runtimeDir, "--config-dir", configDir, "--go", goPath}, backendArgs...), strings.NewReader(""), io.Discard, &serveErrors, version.Info{})
		close(serveDone)
	}()
	shutdown := sync.OnceFunc(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer shutdownCancel()
		var shutdownErrors strings.Builder
		shutdownCode := runNativeCLI(shutdownCtx, []string{"shutdown", "--runtime-dir", runtimeDir}, strings.NewReader(""), io.Discard, &shutdownErrors, version.Info{})
		c.Check(shutdownCode, qt.Equals, 0, qt.Commentf("shutdown: %s", shutdownErrors.String()))
		select {
		case <-serveDone:
			c.Check(serveCode, qt.Equals, 0, qt.Commentf("service: %s", serveErrors.String()))
		case <-time.After(25 * time.Second):
			stop()
			t.Error("native CLI service did not stop")
		}
		stop()
	})
	t.Cleanup(shutdown)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := service.Dial(ctx, runtimeDir)
		if err == nil {
			c.Assert(conn.Close(), qt.IsNil)
			return shutdown
		}
		select {
		case <-serveDone:
			t.Fatalf("service failed: %s", serveErrors.String())
		case <-ctx.Done():
			t.Fatal("service startup expired")
		case <-ticker.C:
		}
	}
}

func seedNativeCLIModuleCache(t *testing.T, ctx context.Context, goPath, root string) {
	t.Helper()
	c := qt.New(t)
	const dependency = "example.test/goplsd-cli-cache"
	moduleCache := filepath.Join(t.TempDir(), "module cache")
	goenv := filepath.Join(t.TempDir(), "go-env")
	proxy := testmodule.Proxy(t, dependency, map[string]string{"dep.go": "package dependency\n"})
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/cli\n\ngo 1.26.11\n\nrequire "+dependency+" "+testmodule.Version+"\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "dependency.go"), []byte("package fixture\nimport _ \""+dependency+"\"\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "other_profile.go"), []byte("//go:build !goplsdclifixture\n\npackage fixture\nimport _ \"example.test/other-profile\"\n"), 0o600), qt.IsNil)
	for _, args := range [][]string{{"env", "-w", "GOMODCACHE=" + moduleCache}, {"mod", "download", "-modcacherw", dependency}} {
		// #nosec G204 G702 -- The explicitly selected SDK operates only on the owned cache and file proxy.
		command := exec.CommandContext(ctx, goPath, args...)
		command.Dir = root
		command.Env = append(os.Environ(), "GOENV="+goenv, "GOMODCACHE=", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local",
			"GOPROXY="+watch.PathURI(proxy), "GOSUMDB=off", "GONOPROXY=none", "GOVCS=*:off", "GOTELEMETRY=off")
		output, err := command.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("prepare native CLI cache: %s", output))
	}
	t.Setenv("GOENV", goenv)
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOFLAGS", "-tags=goplsdclifixture")
	// The package smoke test runs with GOWORK=off, but fixtures have go.work files.
	t.Setenv("GOWORK", "")
}

func exerciseNativeEditorCLI(t *testing.T, parent context.Context, runtimeDir, root string) {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithCancel(parent)
	launcherInput, editorInput := net.Pipe()
	launcherOutput, editorOutput := net.Pipe()
	transport := splitEditorTransport{Conn: editorOutput, write: editorInput}
	var wire, stderr strings.Builder
	done := make(chan struct{})
	code := 0
	go func() {
		code = runNativeCLI(ctx, []string{"lsp", "--runtime-dir", runtimeDir, "--root", root, "--client-name", "packaged editor"}, launcherInput, io.MultiWriter(&wire, launcherOutput), &stderr, version.Info{})
		if err := errors.Join(launcherInput.Close(), launcherOutput.Close()); err != nil {
			code = 1
		}
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		c.Check(transport.Close(), qt.IsNil)
		c.Check(errors.Join(launcherInput.Close(), launcherOutput.Close()), qt.IsNil)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("editor CLI did not terminate after closing its owned stdio transport")
		}
	})
	editor, err := keeper.New(transport, keeper.Options{Identity: contract.Identity{ContextID: "cli-editor", BackendEpoch: 1}, Root: root})
	c.Assert(err, qt.IsNil)
	t.Cleanup(editor.Abort)
	var initialized json.RawMessage
	c.Assert(editor.Call(ctx, "initialize", map[string]any{
		"processId": os.Getpid(), "clientInfo": map[string]string{"name": "packaged editor"},
		"rootUri": keeper.FileURI(root), "workspaceFolders": []map[string]string{{"uri": keeper.FileURI(root), "name": "fixture"}},
		"capabilities":          map[string]any{"workspace": map[string]any{"configuration": true}, "window": map[string]any{"workDoneProgress": true}},
		"initializationOptions": map[string]any{"verboseWorkDoneProgress": true},
	}, &initialized), qt.IsNil)
	c.Assert(string(initialized), qt.Contains, "gopls")
	c.Assert(editor.Notify(ctx, "initialized", map[string]any{}), qt.IsNil)
	c.Assert(editor.Notify(ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": keeper.FileURI(filepath.Join(root, "api.go")), "languageId": "go", "version": 7,
		"text": "package fixture\nfunc EditorCLISentinel() {}\n",
	}}), qt.IsNil)
	loadErr := editor.AwaitInitialLoad(ctx)
	var symbols []struct {
		Name string `json:"name"`
	}
	symbolErr := editor.Call(ctx, "workspace/symbol", map[string]string{"query": "Sentinel"}, &symbols)
	if loadErr != nil || symbolErr != nil || len(symbols) != 1 || symbols[0].Name != "EditorCLISentinel" {
		t.Logf("editor CLI fixture root=%q, initial load: %v", root, loadErr)
		logNativeEditorCLIState(t, ctx, editor, keeper.FileURI(filepath.Join(root, "api.go")))
	}
	c.Assert(loadErr, qt.IsNil)
	c.Assert(symbolErr, qt.IsNil)
	c.Assert(symbols, qt.HasLen, 1)
	c.Assert(symbols[0].Name, qt.Equals, "EditorCLISentinel")
	c.Assert(editor.Call(ctx, "shutdown", nil, nil), qt.IsNil)
	c.Assert(editor.Notify(ctx, "exit", nil), qt.IsNil)
	// Close the editor's stdin while the read loop still drains stdout. A
	// packaged process can otherwise receive SIGPIPE for a final frame after
	// the test drops both sides of a shared net.Pipe.
	c.Assert(editorInput.Close(), qt.IsNil)
	select {
	case <-done:
		c.Assert(code, qt.Equals, 0, qt.Commentf("LSP CLI: %s", stderr.String()))
	case <-ctx.Done():
		t.Fatal("editor stdio launcher did not finish its shutdown/exit handshake")
	}
	// Every emitted byte must be an LSP frame; no broker acknowledgement or
	// human-readable startup message may leak into the language-server stream.
	reader := bufio.NewReaderSize(strings.NewReader(wire.String()), lspwire.MaxHeader)
	frames := 0
	for {
		_, err := reader.Peek(1)
		if errors.Is(err, io.EOF) {
			break
		}
		c.Assert(err, qt.IsNil)
		frame, err := lspwire.Read(reader)
		c.Assert(err, qt.IsNil)
		c.Assert(json.Valid(frame), qt.IsTrue)
		frames++
	}
	c.Assert(frames >= 3, qt.IsTrue)
}

// splitEditorTransport keeps stdout alive while the scripted editor closes
// its input side after sending exit, matching the two independent stdio pipes.
type splitEditorTransport struct {
	net.Conn
	write net.Conn
}

func (p splitEditorTransport) Write(data []byte) (int, error) { return p.write.Write(data) }
func (p splitEditorTransport) SetWriteDeadline(deadline time.Time) error {
	return p.write.SetWriteDeadline(deadline)
}
func (p splitEditorTransport) SetDeadline(deadline time.Time) error {
	return errors.Join(p.SetReadDeadline(deadline), p.write.SetWriteDeadline(deadline))
}
func (p splitEditorTransport) Close() error { return errors.Join(p.Conn.Close(), p.write.Close()) }

func logNativeEditorCLIState(t *testing.T, parent context.Context, client *keeper.Client, uri string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	for _, request := range []struct {
		method string
		params any
	}{
		{"workspace/executeCommand", map[string]any{"command": "gopls.views", "arguments": []any{}}},
		{"textDocument/documentSymbol", map[string]any{"textDocument": map[string]string{"uri": uri}}},
		{"workspace/symbol", map[string]string{"query": "Sentinel"}},
	} {
		var result json.RawMessage
		err := client.Call(ctx, request.method, request.params, &result)
		if len(result) > 8192 {
			result = result[:8192]
		}
		t.Logf("editor native %s: %s; error=%v; cause=%v", request.method, result, err, errors.Unwrap(err))
	}
}

// A release gate selects the actual extracted binary. The default keeps unit
// development independent of packaging; both paths execute identical CLI args.
func runNativeCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, build version.Info) int {
	binary := os.Getenv("GOPLSD_TEST_BINARY")
	if binary == "" {
		return cli.RunContext(ctx, args, stdin, stdout, stderr, build)
	}
	// #nosec G204 G702 -- The opt-in release fixture explicitly selects an owned artifact.
	command := exec.CommandContext(ctx, binary, args...)
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	command.WaitDelay = 5 * time.Second
	if err := command.Run(); err != nil {
		if command.ProcessState != nil && command.ProcessState.ExitCode() >= 0 {
			return command.ProcessState.ExitCode()
		}
		return 1
	}
	return 0
}
