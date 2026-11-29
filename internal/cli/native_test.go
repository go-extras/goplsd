package cli_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/version"
)

func TestNativeCLIStdio(t *testing.T) {
	backend := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if backend == "" {
		t.Skip("native private backend not selected")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	runtimeParent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	// Prepare creates the missing leaf with native owner-only permissions.
	// Keep it short enough for macOS and Windows pathname socket limits.
	runtimeDir := filepath.Join(runtimeParent, "gdc-"+rand.Text()[:12])
	_, err = os.Lstat(runtimeDir)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(runtimeDir), qt.IsNil) })
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/cli\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte("package fixture\nfunc CLISentinel() {}\n"), 0o600), qt.IsNil)
	goPath := os.Getenv("GO")
	if goPath == "" {
		goPath, err = exec.LookPath("go")
		c.Assert(err, qt.IsNil)
	}
	serveCtx, stop := context.WithCancel(ctx)
	var serveErrors strings.Builder
	serveDone := make(chan struct{})
	serveCode := 0
	configDir := filepath.Join(t.TempDir(), "config")
	go func() {
		serveCode = cli.RunContext(serveCtx, []string{"serve", "--runtime-dir", runtimeDir, "--config-dir", configDir, "--backend", backend, "--backend-manifest", backend + ".manifest.json", "--go", goPath}, strings.NewReader(""), io.Discard, &serveErrors, version.Info{})
		close(serveDone)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-serveDone:
			c.Check(serveCode, qt.Equals, 0, qt.Commentf("service: %s", serveErrors.String()))
		case <-time.After(25 * time.Second):
			t.Error("native CLI service did not stop")
		}
	})
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		conn, err := service.Dial(ctx, runtimeDir)
		if err == nil {
			c.Assert(conn.Close(), qt.IsNil)
			break
		}
		select {
		case <-serveDone:
			t.Fatalf("service failed: %s", serveErrors.String())
		case <-ctx.Done():
			t.Fatal("service startup expired")
		case <-ticker.C:
		}
	}
	invoke := func(args ...string) string {
		t.Helper()
		var stdout, stderr strings.Builder
		args = append(args, "--runtime-dir", runtimeDir, "--json")
		code := cli.RunContext(ctx, args, strings.NewReader(""), &stdout, &stderr, version.Info{})
		c.Assert(code, qt.Equals, 0, qt.Commentf("CLI: %s", stderr.String()))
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
		code := cli.RunContext(ctx, []string{"mcp", "--runtime-dir", runtimeDir, "--root", root}, inputReader, io.MultiWriter(outputWriter, &wire), &clientErrors, version.Info{})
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
}
