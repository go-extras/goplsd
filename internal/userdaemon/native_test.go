package userdaemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/localipc"
)

// TestNativeUserDaemonLifecycle is deliberately opt-in: it creates one uniquely
// named per-user job and never discovers or changes a contributor's installation.
// Release qualification sets the opt-in and must fail, not skip, if the native
// user manager or packaged binaries are unavailable.
func TestNativeUserDaemonLifecycle(t *testing.T) {
	if os.Getenv("GOPLSD_TEST_PLATFORM_LIFECYCLE") != "1" {
		t.Skip("native user-service lifecycle qualification not requested")
	}
	c := qt.New(t)
	binary := os.Getenv("GOPLSD_TEST_GOPLSD")
	if binary == "" {
		binary = os.Getenv("GOPLSD_TEST_BINARY")
	}
	backend := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	c.Assert(filepath.IsAbs(binary) && filepath.IsAbs(backend), qt.IsTrue, qt.Commentf("packaged daemon and private backend must be selected"))
	goPath := os.Getenv("GO")
	if goPath == "" {
		var err error
		goPath, err = exec.LookPath("go")
		c.Assert(err, qt.IsNil)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gdi-"+rand.Text()[:10])
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(runtimeDir), qt.IsNil) })
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	installDir := filepath.Join(base, "installation space ž")
	configDir := filepath.Join(base, "registry")
	serviceDir := filepath.Join(base, "service definitions")
	fixture := filepath.Join(base, "workspace ž")
	c.Assert(os.Mkdir(fixture, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fixture, "go.mod"), []byte("module example.com/lifecycle\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fixture, "api.go"), []byte("package lifecycle\nfunc LifecycleSentinel() {}\n"), 0o600), qt.IsNil)
	invoke := func(args ...string) []byte {
		t.Helper()
		data, err := nativeCLI(ctx, binary, args...)
		if err != nil && runtime.GOOS == "windows" && strings.Contains(string(data), "scheduled task differs from the owned installation") {
			logNativeTaskDefinition(t, installDir)
		}
		c.Assert(err, qt.IsNil, qt.Commentf("%v: %s", args, data))
		return data
	}
	installed := false
	t.Cleanup(func() {
		if !installed {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 60*time.Second)
		defer stop()
		data, err := nativeCLI(cleanup, binary, "daemon", "uninstall", "--install-dir", installDir)
		c.Check(err, qt.IsNil, qt.Commentf("owned service cleanup: %s", data))
	})
	installArgs := []string{"daemon", "install", "--install-dir", installDir, "--service-dir", serviceDir, "--runtime-dir", runtimeDir, "--config-dir", configDir, "--executable", binary, "--backend", backend, "--backend-manifest", backend + ".manifest.json", "--go", goPath, "--json"}
	// Mark before invoking: a failed registration may retain verified files,
	// and cleanup must still remove only this fixture's uniquely named job.
	installed = true
	invoke(installArgs...)
	invoke(installArgs...)
	invoke("daemon", "start", "--install-dir", installDir, "--json")
	var initial Status
	c.Assert(json.Unmarshal(invoke("daemon", "doctor", "--install-dir", installDir, "--json"), &initial), qt.IsNil)
	c.Assert(initial.Ready, qt.IsTrue)
	c.Assert(initial.Go, qt.Equals, goPath)
	invoke("project", "add", "--root", fixture, "--discovery", "none", "--runtime-dir", runtimeDir, "--json")
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	// A controlled prior-version fixture uses identical executable code with
	// a benign trailing marker, giving a distinct immutable artifact digest.
	// This exercises Windows locked-executable replacement without overwriting
	// the selected executable or pretending to be an earlier public release.
	candidate := filepath.Join(base, "goplsd-upgrade")
	if runtime.GOOS == "windows" {
		candidate += ".exe"
	}
	digest, err := digestFile(ctx, binary)
	c.Assert(err, qt.IsNil)
	c.Assert(copyVerified(ctx, binary, candidate, digest, true), qt.IsNil)
	file, err := os.OpenFile(candidate, os.O_APPEND|os.O_WRONLY, 0)
	c.Assert(err, qt.IsNil)
	_, err = file.WriteString("\ngoplsd native lifecycle prior-version fixture\n")
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	invoke("daemon", "update", "--install-dir", installDir, "--executable", candidate, "--backend", backend, "--backend-manifest", backend+".manifest.json", "--go", goPath, "--json")
	var upgraded Status
	c.Assert(json.Unmarshal(invoke("daemon", "status", "--install-dir", installDir, "--json"), &upgraded), qt.IsNil)
	c.Assert(upgraded.Ready, qt.IsTrue)
	c.Assert(upgraded.Executable, qt.Not(qt.Equals), initial.Executable)
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	invoke("daemon", "rollback", "--install-dir", installDir, "--json")
	var restored Status
	c.Assert(json.Unmarshal(invoke("daemon", "status", "--install-dir", installDir, "--json"), &restored), qt.IsNil)
	c.Assert(restored.Executable, qt.Equals, initial.Executable)
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	invoke("daemon", "stop", "--install-dir", installDir, "--json")
	c.Assert(stoppedLocks(runtimeDir), qt.IsNil)
	invoke("daemon", "start", "--install-dir", installDir, "--json")
	invoke("daemon", "uninstall", "--install-dir", installDir, "--json")
	installed = false
	c.Assert(stoppedLocks(runtimeDir), qt.IsNil)
	_, err = os.Stat(filepath.Join(configDir, "registry.json"))
	c.Assert(err, qt.IsNil)
	_, err = os.Stat(initial.Definition)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	invoke("daemon", "uninstall", "--install-dir", installDir, "--json")
}

func logNativeTaskDefinition(t *testing.T, installDir string) {
	t.Helper()
	m, err := New(Options{InstallDir: installDir})
	if err != nil {
		t.Logf("read owned task diagnostic: %v", err)
		return
	}
	state, err := m.load()
	if err != nil {
		t.Logf("read owned installation diagnostic: %v", err)
		return
	}
	t.Logf("owned task label=%q owner SID=%q", state.Label, state.Owner)
	expected, err := readPrivate(definitionPath(state), maxState)
	if err != nil {
		t.Logf("read expected task definition: %v", err)
	} else {
		expected = decodeTaskOutput(expected)
		t.Logf("expected owned task XML: %q", expected[:min(len(expected), 16<<10)])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	actual, err := runCommand(ctx, "schtasks.exe", "/Query", "/TN", state.Label, "/XML")
	t.Logf("actual owned task XML: %q (query error: %v)", actual[:min(len(actual), 16<<10)], err)
}

func nativeCLI(ctx context.Context, binary string, args ...string) ([]byte, error) {
	// #nosec G204 G702 -- Qualification explicitly selects this owned packaged
	// binary; fixture arguments never name a developer's live service.
	command := exec.CommandContext(ctx, binary, args...)
	command.WaitDelay = time.Second
	return command.CombinedOutput()
}

func nativeSemantic(t *testing.T, ctx context.Context, binary, runtimeDir, root string) {
	t.Helper()
	c := qt.New(t)
	// #nosec G204 G702 -- Explicitly selected packaged binary and owned fixture.
	command := exec.CommandContext(ctx, binary, "mcp", "--runtime-dir", runtimeDir, "--root", root)
	command.Stderr = io.Discard
	command.WaitDelay = time.Second
	client := mcp.NewClient(&mcp.Implementation{Name: "platform-lifecycle", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(session.Close(), qt.IsNil) })
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "LifecycleSentinel"}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	data, err := json.Marshal(result.Content)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "LifecycleSentinel")
	c.Assert(session.Close(), qt.IsNil)
}
