package userdaemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/testdir"
	"github.com/go-extras/goplsd/internal/watch"
)

const nativeLifecycleSource = "package lifecycle\nfunc LifecycleSentinel() {}\nfunc use() { LifecycleSentinel() }\n"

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
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	installDir := filepath.Join(base, "installation space ž")
	configDir := filepath.Join(base, "registry")
	serviceDir := filepath.Join(base, "service definitions")
	fixture := filepath.Join(base, "workspace ž")
	c.Assert(os.Mkdir(fixture, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fixture, "go.mod"), []byte("module example.com/lifecycle\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fixture, "api.go"), []byte(nativeLifecycleSource), 0o600), qt.IsNil)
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
	var initial Status
	c.Assert(json.Unmarshal(invoke(installArgs...), &initial), qt.IsNil)
	verifyNativeInstalledAuthentication(t, ctx, initial.Executable)
	invoke("daemon", "start", "--install-dir", installDir, "--json")
	c.Assert(json.Unmarshal(invoke("daemon", "doctor", "--install-dir", installDir, "--json"), &initial), qt.IsNil)
	c.Assert(initial.Ready, qt.IsTrue)
	c.Assert(initial.Go, qt.Equals, goPath)
	nativePriority(t, ctx, installDir)
	storeEnabled := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	profiles := map[string]project.Profile{"default": {}}
	if storeEnabled {
		profiles["index"] = project.Profile{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, CGO: "0", GOWORK: "off"}
	}
	registration, err := json.Marshal(project.Config{Root: fixture, Discovery: "none", Profiles: profiles})
	c.Assert(err, qt.IsNil)
	config := filepath.Join(base, "project.json")
	c.Assert(os.WriteFile(config, registration, 0o600), qt.IsNil)
	invoke("project", "add", "--config", config, "--runtime-dir", runtimeDir, "--json")
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	if storeEnabled {
		nativeIndexedArtifact(t, ctx, binary, runtimeDir, fixture, false)
	}
	// A whitespace-only change to valid backend provenance creates a distinct
	// immutable installation without changing either signed executable. This
	// still replaces the path of a running (and on Windows, locked) binary,
	// while avoiding a fabricated prior release or invalidated Apple signature.
	candidateManifest := filepath.Join(base, "backend-upgrade.json")
	// #nosec G304 G703 -- Reads the sidecar of the explicitly selected packaged
	// backend; this test never discovers a developer's live installation.
	manifestBytes, err := os.ReadFile(backend + ".manifest.json")
	c.Assert(err, qt.IsNil)
	// #nosec G703 -- Writes a new fixture only inside this test's owned t.TempDir.
	c.Assert(os.WriteFile(candidateManifest, append([]byte("\n"), manifestBytes...), 0o600), qt.IsNil)
	invoke("daemon", "update", "--install-dir", installDir, "--executable", binary, "--backend", backend, "--backend-manifest", candidateManifest, "--go", goPath, "--json")
	var upgraded Status
	c.Assert(json.Unmarshal(invoke("daemon", "status", "--install-dir", installDir, "--json"), &upgraded), qt.IsNil)
	c.Assert(upgraded.Ready, qt.IsTrue)
	c.Assert(upgraded.Executable, qt.Not(qt.Equals), initial.Executable)
	verifyNativeInstalledAuthentication(t, ctx, upgraded.Executable)
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	if storeEnabled {
		nativeIndexedArtifact(t, ctx, binary, runtimeDir, fixture, true)
	}
	invoke("daemon", "rollback", "--install-dir", installDir, "--json")
	var restored Status
	c.Assert(json.Unmarshal(invoke("daemon", "status", "--install-dir", installDir, "--json"), &restored), qt.IsNil)
	c.Assert(restored.Executable, qt.Equals, initial.Executable)
	verifyNativeInstalledAuthentication(t, ctx, restored.Executable)
	nativeSemantic(t, ctx, binary, runtimeDir, fixture)
	if storeEnabled {
		nativeIndexedArtifact(t, ctx, binary, runtimeDir, fixture, true)
	}
	invoke("daemon", "stop", "--install-dir", installDir, "--json")
	c.Assert(stoppedLocks(runtimeDir), qt.IsNil)
	invoke("daemon", "start", "--install-dir", installDir, "--json")
	if storeEnabled {
		nativeIndexedArtifact(t, ctx, binary, runtimeDir, fixture, true)
		nativeArtifactCrashRecovery(t, ctx, binary, installDir, runtimeDir, fixture)
	}
	invoke("daemon", "uninstall", "--install-dir", installDir, "--json")
	installed = false
	c.Assert(stoppedLocks(runtimeDir), qt.IsNil)
	_, err = os.Stat(filepath.Join(configDir, "registry.json"))
	c.Assert(err, qt.IsNil)
	_, err = os.Stat(initial.Definition)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	invoke("daemon", "uninstall", "--install-dir", installDir, "--json")
}

func verifyNativeInstalledAuthentication(t *testing.T, ctx context.Context, executable string) {
	t.Helper()
	verifyInstalledDownload(t, ctx, executable)
	verifyInstalledDownload(t, ctx, filepath.Join(filepath.Dir(executable), "gopls"))
}

func verifyInstalledDownload(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	if os.Getenv("GOPLSD_TEST_MACOS_SIGNING") != "1" {
		return
	}
	c := qt.New(t)
	c.Assert(runtime.GOOS, qt.Equals, "darwin")
	const requirement = `anchor apple generic and certificate leaf[subject.OU] = "G663WAP3L2" and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and notarized`
	// #nosec G204 G702 -- System verification tools inspect only binaries
	// from this test's owned, explicitly selected installation directory.
	quarantine := exec.CommandContext(ctx, "/usr/bin/xattr", "-p", "com.apple.quarantine", path)
	quarantine.WaitDelay = time.Second
	data, err := quarantine.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("installed executable lost quarantine: %s: %s", path, data))
	c.Assert(strings.TrimSpace(string(data)), qt.Not(qt.Equals), "")
	// #nosec G204 G702 -- Requires Apple-issued publisher identity and an
	// online notarization ticket for the same owned installed executable.
	verification := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "--all-architectures", "--verbose=4", "-R="+requirement, "--check-notarization", path)
	verification.WaitDelay = time.Second
	data, err = verification.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("installed executable authentication failed: %s: %s", path, data))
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

// The native job changes the installation path on update while keeping the
// broker image identical, so each new process can restore the same namespace.
func nativeIndexedArtifact(t *testing.T, ctx context.Context, binary, runtimeDir, root string, restored bool) {
	t.Helper()
	c := qt.New(t)
	session := nativeIndexedDefinition(t, ctx, binary, runtimeDir, root)
	index, err := nativeIndexStatus(ctx, binary, runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(index.StoreErrors, qt.Equals, 0)
	if restored {
		c.Assert(index.StoreHits, qt.Equals, 1)
		c.Assert(index.TypeChecks, qt.Equals, 0)
	} else {
		c.Assert(index.StoreHits, qt.Equals, 0)
		c.Assert(index.TypeChecks, qt.Equals, 1)
	}
	c.Assert(session.Close(), qt.IsNil)
}

func nativeIndexedDefinition(t *testing.T, ctx context.Context, binary, runtimeDir, root string) *mcp.ClientSession {
	t.Helper()
	c := qt.New(t)
	// #nosec G204 G702 -- Explicitly selected packaged binary and owned fixture.
	command := exec.CommandContext(ctx, binary, "mcp", "--indexed", "--profile", "index", "--runtime-dir", runtimeDir, "--root", root)
	command.Stderr = io.Discard
	command.WaitDelay = time.Second
	client := mcp.NewClient(&mcp.Implementation{Name: "platform-lifecycle", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(session.Close(), qt.IsNil) })
	const symbol = "LifecycleSentinel"
	uri := watch.PathURI(filepath.Join(root, "api.go"))
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "goplsd_index_definition",
		Arguments: map[string]any{
			"uri": uri, "byteOffset": strings.LastIndex(nativeLifecycleSource, symbol),
		},
	})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%+v", result.Content))
	data, err := json.Marshal(result.StructuredContent)
	c.Assert(err, qt.IsNil)
	var answer struct {
		Locations []keeper.Location `json:"locations"`
	}
	c.Assert(json.Unmarshal(data, &answer), qt.IsNil)
	c.Assert(answer.Locations, qt.DeepEquals, []keeper.Location{{URI: uri, Range: keeper.Range{
		Start: keeper.Position{Line: 1, Character: 5},
		End:   keeper.Position{Line: 1, Character: 5 + len(symbol)},
	}}})
	return session
}

func nativeIndexStatus(ctx context.Context, binary, runtimeDir string) (service.IndexStatus, error) {
	data, err := nativeCLI(ctx, binary, "status", "--runtime-dir", runtimeDir, "--json")
	if err != nil {
		return service.IndexStatus{}, fmt.Errorf("read native index status: %w: %s", err, data)
	}
	var status struct {
		Result service.Status `json:"result"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return service.IndexStatus{}, err
	}
	index := status.Result.Index
	if index.ArtifactStoreUnavailable != "" || index.ArtifactStore == nil {
		return index, fmt.Errorf("native artifact store unavailable: %q", index.ArtifactStoreUnavailable)
	}
	return index, nil
}

// nativePriority asks the real service manager which priority it applies.
func nativePriority(t *testing.T, ctx context.Context, installDir string) {
	t.Helper()
	c := qt.New(t)
	m, err := New(Options{InstallDir: installDir})
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	switch runtime.GOOS {
	case "darwin":
		data, err := m.runner(ctx, "launchctl", "print", domain(state)+"/"+state.Label)
		c.Assert(err, qt.IsNil)
		c.Assert(string(data), qt.Contains, "spawn type = interactive")
	case "windows":
		data, err := m.runner(ctx, "schtasks.exe", "/Query", "/TN", state.Label, "/XML")
		c.Assert(err, qt.IsNil)
		c.Assert(string(data), qt.Contains, normalPriority)
	}
}

// nativeJob returns the program and the process that launchd started, or an
// empty path on other systems. The active version is a child of the launcher.
func nativeJob(t *testing.T, ctx context.Context, installDir string) (program, pid string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return "", ""
	}
	c := qt.New(t)
	m, err := New(Options{InstallDir: installDir})
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	data, err := m.runner(ctx, "launchctl", "print", domain(state)+"/"+state.Label)
	c.Assert(err, qt.IsNil)
	for line := range strings.Lines(string(data)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " = ")
		switch {
		case key == "program" && program == "":
			program = value
		case key == "pid" && pid == "":
			pid = value
		}
	}
	return program, pid
}

func nativeArtifactCrashRecovery(t *testing.T, ctx context.Context, binary, installDir, runtimeDir, root string) {
	t.Helper()
	c := qt.New(t)
	// Commit a different package key in this lifetime without changing the
	// probe's source offsets. A restore of the old key cannot pass.
	source := nativeLifecycleSource + "func RecoveryMarker() {}\n"
	// #nosec G703 -- root is the test's owned temporary checkout.
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte(source), 0o600), qt.IsNil)
	session := nativeIndexedDefinition(t, ctx, binary, runtimeDir, root)
	save, stopSave := context.WithTimeout(ctx, 10*time.Second)
	defer stopSave()
	c.Assert(waitFor(save, func(ctx context.Context) error {
		index, err := nativeIndexStatus(ctx, binary, runtimeDir)
		if err != nil {
			return err
		}
		store := index.ArtifactStore
		if index.TypeChecks != 1 || store.Saved != 1 || store.Pending != 0 || store.Failed != 0 || store.Dropped != 0 {
			return fmt.Errorf("waiting for one committed changed artifact: index=%+v writer=%+v", index.Ownership, *store)
		}
		return nil
	}), qt.IsNil)
	c.Assert(session.Close(), qt.IsNil)

	m, err := New(Options{InstallDir: installDir})
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(state.RuntimeDir, qt.Equals, runtimeDir)
	c.Assert(m.checkDefinition(state), qt.IsNil)
	c.Assert(probeBroker(ctx, runtimeDir, state.Label), qt.IsNil)
	switch runtime.GOOS {
	case "linux":
		_, err = m.runner(ctx, "systemctl", "--user", "kill", "--kill-whom=main", "--signal=KILL", state.Label+".service")
	case "darwin":
		// First the launcher dies, and launchd has to end its child, which holds
		// the locks of the installation. Then the service dies.
		_, launcher := nativeJob(t, ctx, installDir)
		_, err = m.runner(ctx, "launchctl", "kill", "SIGKILL", domain(state)+"/"+state.Label)
		c.Assert(err, qt.IsNil)
		again, stopAgain := context.WithTimeout(ctx, 30*time.Second)
		defer stopAgain()
		c.Assert(waitFor(again, func(ctx context.Context) error {
			if _, pid := nativeJob(t, ctx, installDir); pid == "" || pid == launcher {
				return errors.New("waiting for another launcher")
			}
			return probeBroker(ctx, runtimeDir, state.Label)
		}), qt.IsNil)
		_, launcher = nativeJob(t, ctx, installDir)
		_, err = m.runner(ctx, "pkill", "-KILL", "-P", launcher)
	default:
		t.Fatal("crash recovery requires a Unix service manager")
	}
	c.Assert(err, qt.IsNil)

	restart, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c.Assert(waitFor(restart, func(ctx context.Context) error {
		if err := probeBroker(ctx, runtimeDir, state.Label); err != nil {
			return err
		}
		index, err := nativeIndexStatus(ctx, binary, runtimeDir)
		if err != nil {
			return err
		}
		// Saved counts writes since this broker started. The previous
		// lifetime has one committed save and can never report zero.
		if index.ArtifactStore.Saved != 0 {
			return errors.New("waiting for the replacement broker")
		}
		return nil
	}), qt.IsNil)
	nativeIndexedArtifact(t, ctx, binary, runtimeDir, root, true)
}
