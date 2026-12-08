package userdaemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/project"
)

var errInjectedStart = errors.New("injected native start failure")

// TestNativeLifecycleRefusalAndRecovery uses the packaged binaries and the real
// per-user service manager. A mismatched backend manifest and an unsupported
// registry change nothing, one failed activation restores the working
// generation, and a linked SDK in a non-default location is recorded and used
// even when PATH selects a failing go launcher first.
func TestNativeLifecycleRefusalAndRecovery(t *testing.T) {
	binary, backend, goPath := nativeLifecycleInputs(t)
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	indexed := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	profiles := map[string]project.Profile{"default": {}}
	if indexed {
		profiles["index"] = project.Profile{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, CGO: "0", GOWORK: "off"}
	}
	n := newNativeInstallation(t, ctx, goPath, profiles, binary)
	initial := n.install(binary, backend)
	n.answers(binary, indexed)

	// Qualification refuses a manifest that describes another backend before
	// it stages anything or drains the running service.
	accepted := n.files()
	data, err := nativeCLI(ctx, binary, "daemon", "update", "--install-dir", n.installDir, "--executable", binary, "--backend", backend, "--backend-manifest", nativeMismatchedManifest(t, backend, n.base), "--go", goPath, "--json")
	c.Assert(err, qt.IsNotNil, qt.Commentf("mismatched backend manifest was accepted: %s", data))
	c.Assert(string(data), qt.Contains, string(contract.CodeUnsupportedBackend))
	c.Assert(n.files(), qt.DeepEquals, accepted)
	n.unchanged(binary, initial)
	n.answers(binary, indexed)

	n.unsupportedRegistry(binary, initial.Label)
	n.answers(binary, indexed)

	n.failActivation(binary, backend, nativeManifestVariant(t, backend, n.base, "backend-injected.json"))
	n.unchanged(binary, initial)
	n.answers(binary, indexed)

	// The update records the linked launcher, not a PATH lookup. PATH names a
	// failing go first; the service must still resolve the selected SDK.
	alternate, err := linkedGoSDK(ctx, goPath, n.base, os.Environ())
	c.Assert(err, qt.IsNil)
	decoy := nativeDecoyGo(t, n.base)
	environment := setEnvironment(os.Environ(), "PATH", decoy+string(filepath.ListSeparator)+os.Getenv("PATH"))
	n.runEnv(binary, environment, "daemon", "update", "--install-dir", n.installDir, "--executable", binary, "--backend", backend, "--backend-manifest", backend+".manifest.json", "--go", alternate, "--json")
	selected := n.status(binary)
	c.Assert(selected.Ready, qt.IsTrue)
	c.Assert(selected.Executable, qt.Equals, initial.Executable)
	c.Assert(selected.Go, qt.Equals, alternate)
	n.sdk(binary, alternate)
	n.answers(binary, indexed)
	n.run(binary, "daemon", "rollback", "--install-dir", n.installDir, "--json")
	restored := n.status(binary)
	c.Assert(restored.Ready, qt.IsTrue)
	c.Assert(restored.Go, qt.Equals, goPath)
	n.sdk(binary, goPath)
	n.answers(binary, indexed)

	registry := n.registry()
	n.run(binary, "daemon", "uninstall", "--install-dir", n.installDir, "--json")
	n.installed = false
	c.Assert(stoppedLocks(n.runtimeDir), qt.IsNil)
	_, err = os.Stat(initial.Definition)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(n.registry(), qt.DeepEquals, registry)
}

// nativeLifecycleInputs applies the same opt-in and packaged-binary selection
// as TestNativeUserDaemonLifecycle.
func nativeLifecycleInputs(t *testing.T) (binary, backend, goPath string) {
	t.Helper()
	if os.Getenv("GOPLSD_TEST_PLATFORM_LIFECYCLE") != "1" {
		t.Skip("native user-service lifecycle qualification not requested")
	}
	c := qt.New(t)
	binary = os.Getenv("GOPLSD_TEST_GOPLSD")
	if binary == "" {
		binary = os.Getenv("GOPLSD_TEST_BINARY")
	}
	backend = os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	c.Assert(filepath.IsAbs(binary) && filepath.IsAbs(backend), qt.IsTrue, qt.Commentf("packaged daemon and private backend must be selected"))
	goPath = os.Getenv("GO")
	if goPath == "" {
		var err error
		goPath, err = exec.LookPath("go")
		c.Assert(err, qt.IsNil)
	}
	return binary, backend, goPath
}

// nativeInstallation owns one uniquely named per-user installation, its
// runtime directory and a fixture module registration. Cleanup removes only
// this installation's service, trying each named CLI in turn.
type nativeInstallation struct {
	t          *testing.T
	c          *qt.C
	ctx        context.Context
	goPath     string
	base       string
	runtimeDir string
	installDir string
	serviceDir string
	configDir  string
	root       string
	config     string
	profiles   map[string]project.Profile
	installed  bool
}

func newNativeInstallation(t *testing.T, ctx context.Context, goPath string, profiles map[string]project.Profile, uninstallers ...string) *nativeInstallation {
	t.Helper()
	c := qt.New(t)
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	n := &nativeInstallation{t: t, c: c, ctx: ctx, goPath: goPath, profiles: profiles, runtimeDir: filepath.Join(parent, "gdi-"+rand.Text()[:10])}
	c.Assert(localipc.Prepare(n.runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(n.runtimeDir), qt.IsNil) })
	n.base, err = filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	n.installDir = filepath.Join(n.base, "installation space ž")
	n.serviceDir = filepath.Join(n.base, "service definitions")
	n.configDir = filepath.Join(n.base, "registry")
	n.root = filepath.Join(n.base, "workspace ž")
	c.Assert(os.Mkdir(n.root, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(n.root, "go.mod"), []byte("module example.com/lifecycle\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(n.root, "api.go"), []byte(nativeLifecycleSource), 0o600), qt.IsNil)
	registration, err := json.Marshal(project.Config{Root: n.root, Discovery: "none", Profiles: profiles})
	c.Assert(err, qt.IsNil)
	n.config = filepath.Join(n.base, "project.json")
	c.Assert(os.WriteFile(n.config, registration, 0o600), qt.IsNil)
	t.Cleanup(func() {
		if !n.installed {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 60*time.Second)
		defer stop()
		var failures []string
		for _, binary := range uninstallers {
			data, err := nativeCLI(cleanup, binary, "daemon", "uninstall", "--install-dir", n.installDir)
			if err == nil {
				return
			}
			failures = append(failures, fmt.Sprintf("%s: %v: %s", binary, err, data))
		}
		t.Errorf("owned service cleanup: %s", strings.Join(failures, "; "))
	})
	return n
}

func (n *nativeInstallation) run(binary string, args ...string) []byte {
	n.t.Helper()
	return n.runEnv(binary, nil, args...)
}

// runEnv runs a packaged CLI with an explicit environment; nil inherits the
// test process environment.
func (n *nativeInstallation) runEnv(binary string, environment []string, args ...string) []byte {
	n.t.Helper()
	// #nosec G204 G702 -- Qualification explicitly selects this owned packaged
	// binary; fixture arguments never name a developer's live service.
	command := exec.CommandContext(n.ctx, binary, args...)
	command.Env = environment
	command.WaitDelay = time.Second
	data, err := command.CombinedOutput()
	if err != nil && runtime.GOOS == "windows" && strings.Contains(string(data), "scheduled task differs from the owned installation") {
		logNativeTaskDefinition(n.t, n.installDir)
	}
	n.c.Assert(err, qt.IsNil, qt.Commentf("%v: %s", args, data))
	return data
}

// install uses the given release's own CLI to install, start and register the
// fixture. Marking the installation first lets cleanup remove a partially
// registered job.
func (n *nativeInstallation) install(binary, backend string) Status {
	n.t.Helper()
	n.installed = true
	n.run(binary, "daemon", "install", "--install-dir", n.installDir, "--service-dir", n.serviceDir, "--runtime-dir", n.runtimeDir, "--config-dir", n.configDir, "--executable", binary, "--backend", backend, "--backend-manifest", backend+".manifest.json", "--go", n.goPath, "--json")
	n.run(binary, "daemon", "start", "--install-dir", n.installDir, "--json")
	installed := n.status(binary)
	n.c.Assert(installed.Ready, qt.IsTrue)
	n.c.Assert(installed.Go, qt.Equals, n.goPath)
	n.run(binary, "project", "add", "--config", n.config, "--runtime-dir", n.runtimeDir, "--json")
	return installed
}

func (n *nativeInstallation) status(binary string) Status {
	n.t.Helper()
	var installed Status
	n.c.Assert(json.Unmarshal(n.run(binary, "daemon", "status", "--install-dir", n.installDir, "--json"), &installed), qt.IsNil)
	return installed
}

// answers requires correct fixture answers through the given client binary.
// An active process, socket or successful initialize is not readiness.
func (n *nativeInstallation) answers(binary string, indexed bool) {
	n.t.Helper()
	nativeSemantic(n.t, n.ctx, binary, n.runtimeDir, n.root)
	if indexed {
		session := nativeIndexedDefinition(n.t, n.ctx, binary, n.runtimeDir, n.root)
		n.c.Assert(session.Close(), qt.IsNil)
	}
}

// unchanged checks that a refused or recovered operation left the working
// generation, launcher and readiness as they were.
func (n *nativeInstallation) unchanged(binary string, expected Status) {
	n.t.Helper()
	current := n.status(binary)
	n.c.Assert(current.Ready, qt.IsTrue)
	n.c.Assert(current.Version, qt.Equals, expected.Version)
	n.c.Assert(current.Executable, qt.Equals, expected.Executable)
	n.c.Assert(current.Previous, qt.Equals, expected.Previous)
	n.c.Assert(current.Go, qt.Equals, expected.Go)
	_, err := os.Stat(filepath.Join(n.installDir, journalName))
	n.c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}

// files returns the installation state bytes and retained generation names.
func (n *nativeInstallation) files() []string {
	n.t.Helper()
	// #nosec G304 G703 -- Reads this test's owned installation state.
	state, err := os.ReadFile(filepath.Join(n.installDir, stateName))
	n.c.Assert(err, qt.IsNil)
	entries, err := os.ReadDir(filepath.Join(n.installDir, "versions"))
	n.c.Assert(err, qt.IsNil)
	result := []string{string(state)}
	for _, entry := range entries {
		result = append(result, entry.Name())
	}
	return result
}

func (n *nativeInstallation) registry() []byte {
	n.t.Helper()
	// #nosec G304 G703 -- Reads this test's owned project registry.
	data, err := os.ReadFile(filepath.Join(n.configDir, "registry.json"))
	n.c.Assert(err, qt.IsNil)
	return data
}

// writeRegistry replaces the registry contents in place under the registry
// lock, keeping the private file's identity and permissions.
func (n *nativeInstallation) writeRegistry(data []byte) {
	n.t.Helper()
	var lock *localipc.LockFile
	n.c.Assert(waitFor(n.ctx, func(context.Context) error {
		var err error
		lock, err = localipc.Lock(n.configDir, "registry.lock")
		return err
	}), qt.IsNil)
	// #nosec G703 -- Rewrites only this test's owned registry file.
	err := os.WriteFile(filepath.Join(n.configDir, "registry.json"), data, 0o600)
	n.c.Assert(errors.Join(err, lock.Close()), qt.IsNil)
}

// unsupportedRegistry documents current behavior for a registry format this
// release does not read: registration is refused with invalid_configuration
// and the bytes are never migrated. The broker readiness probe lists the
// registry, so the installed service reports not ready until the accepted
// bytes return. Lifecycle operations do not inspect the registry themselves.
func (n *nativeInstallation) unsupportedRegistry(binary, label string) {
	n.t.Helper()
	accepted := n.registry()
	var fields map[string]json.RawMessage
	n.c.Assert(json.Unmarshal(accepted, &fields), qt.IsNil)
	fields["version"] = json.RawMessage(fmt.Sprint(project.SchemaVersion + 1))
	future, err := json.MarshalIndent(fields, "", "  ")
	n.c.Assert(err, qt.IsNil)
	n.writeRegistry(future)

	data, err := nativeCLI(n.ctx, binary, "project", "add", "--config", n.config, "--runtime-dir", n.runtimeDir, "--json")
	n.c.Assert(err, qt.IsNotNil, qt.Commentf("unsupported registry accepted a registration: %s", data))
	n.c.Assert(string(data), qt.Contains, string(contract.CodeInvalidConfiguration))
	data, err = nativeCLI(n.ctx, binary, "status", "--runtime-dir", n.runtimeDir, "--json")
	n.c.Assert(err, qt.IsNotNil, qt.Commentf("broker status listed an unsupported registry: %s", data))
	n.c.Assert(string(data), qt.Contains, string(contract.CodeInvalidConfiguration))
	n.c.Assert(probeBroker(n.ctx, n.runtimeDir, label), qt.ErrorMatches, ".*invalid_configuration.*")
	n.c.Assert(n.status(binary).Ready, qt.IsFalse)
	n.c.Assert(n.registry(), qt.DeepEquals, future)

	n.writeRegistry(accepted)
	ready, cancel := context.WithTimeout(n.ctx, 30*time.Second)
	defer cancel()
	n.c.Assert(waitFor(ready, func(ctx context.Context) error { return probeBroker(ctx, n.runtimeDir, label) }), qt.IsNil)
	n.c.Assert(n.status(binary).Ready, qt.IsTrue)
	n.c.Assert(n.registry(), qt.DeepEquals, accepted)
}

// failActivation updates to a distinct candidate through the production
// manager and the real user manager, but replaces the candidate's start
// request with an error. Recovery must restore and restart the generation that
// was working, with identical installation state and no retained journal.
func (n *nativeInstallation) failActivation(binary, backend, manifest string) {
	n.t.Helper()
	m, err := New(Options{InstallDir: n.installDir, ServiceDir: n.serviceDir, RuntimeDir: n.runtimeDir, ConfigDir: n.configDir, Executable: binary, Backend: backend, Manifest: manifest, Go: n.goPath})
	n.c.Assert(err, qt.IsNil)
	working, err := m.load()
	n.c.Assert(err, qt.IsNil)
	injected := injectStartFailure(m, working.Active.ID)
	_, err = m.Update(n.ctx)
	n.c.Assert(err, qt.ErrorIs, errInjectedStart)
	n.c.Assert(err, qt.ErrorMatches, "activation failed; previous version restored: .*")
	n.c.Assert(*injected, qt.Equals, 1)
	restored, err := m.load()
	n.c.Assert(err, qt.IsNil)
	n.c.Assert(restored, qt.DeepEquals, working)
}

// sdk compares the SDK the running service resolved for the fixture with the
// selected launcher: the same executable and the version it reports.
func (n *nativeInstallation) sdk(binary, launcher string) {
	n.t.Helper()
	var doctor struct {
		Result struct {
			Context *struct {
				Profile struct {
					GoPath    string `json:"goPath"`
					GoVersion string `json:"goVersion"`
				} `json:"profile"`
			} `json:"context"`
		} `json:"result"`
	}
	n.c.Assert(json.Unmarshal(n.run(binary, "doctor", "--runtime-dir", n.runtimeDir, "--root", n.root, "--json"), &doctor), qt.IsNil)
	n.c.Assert(doctor.Result.Context, qt.IsNotNil)
	profile := doctor.Result.Context.Profile
	version, err := goEnvironmentValue(n.ctx, launcher, os.Environ(), "GOVERSION")
	n.c.Assert(err, qt.IsNil)
	n.c.Assert(profile.GoVersion, qt.Equals, version)
	resolved, err := filepath.EvalSymlinks(profile.GoPath)
	n.c.Assert(err, qt.IsNil)
	expected, err := filepath.EvalSymlinks(launcher)
	n.c.Assert(err, qt.IsNil)
	n.c.Assert(resolved, qt.Equals, expected)
}

// injectStartFailure fails the user manager's first start request for any
// generation other than working, the boundary the fixture manager uses for
// failVersion. Every other service-manager command runs unchanged.
func injectStartFailure(m *Manager, working string) *int {
	injected := new(int)
	run := m.runner
	m.runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if *injected == 0 && startRequest(name, args) {
			if state, err := m.load(); err == nil && state.Active.ID != working {
				*injected++
				return nil, errInjectedStart
			}
		}
		return run(ctx, name, args...)
	}
	return injected
}

func startRequest(name string, args []string) bool {
	switch name {
	case "systemctl":
		return len(args) > 1 && args[0] == "--user" && args[1] == "start"
	case "launchctl":
		return len(args) > 0 && (args[0] == "bootstrap" || args[0] == "kickstart")
	case "schtasks.exe":
		return len(args) > 0 && args[0] == "/Run"
	default:
		return false
	}
}

// nativeManifestVariant writes valid provenance with leading whitespace. Its
// distinct digest makes a distinct immutable generation of the same binaries.
func nativeManifestVariant(t *testing.T, backend, directory, name string) string {
	t.Helper()
	c := qt.New(t)
	// #nosec G304 G703 -- Reads the sidecar of the explicitly selected backend.
	data, err := os.ReadFile(backend + ".manifest.json")
	c.Assert(err, qt.IsNil)
	variant := filepath.Join(directory, name)
	// #nosec G703 -- Writes a new fixture inside this test's owned directory.
	c.Assert(os.WriteFile(variant, append([]byte("\n\n"), data...), 0o600), qt.IsNil)
	return variant
}

// nativeMismatchedManifest keeps every pinned field but records a binary
// digest that describes no backend.
func nativeMismatchedManifest(t *testing.T, backend, directory string) string {
	t.Helper()
	c := qt.New(t)
	// #nosec G304 G703 -- Reads the sidecar of the explicitly selected backend.
	data, err := os.ReadFile(backend + ".manifest.json")
	c.Assert(err, qt.IsNil)
	var fields map[string]any
	c.Assert(json.Unmarshal(data, &fields), qt.IsNil)
	c.Assert(fields["binarySHA256"], qt.Not(qt.Equals), strings.Repeat("0", 64))
	fields["binarySHA256"] = strings.Repeat("0", 64)
	data, err = json.Marshal(fields)
	c.Assert(err, qt.IsNil)
	mismatched := filepath.Join(directory, "backend-mismatched.json")
	// #nosec G703 -- Writes a new fixture inside this test's owned directory.
	c.Assert(os.WriteFile(mismatched, data, 0o600), qt.IsNil)
	return mismatched
}

// linkedGoSDK links the selected launcher's GOROOT into a directory whose
// name contains a space and a non-ASCII character. The go command derives
// GOROOT from its executable path, so the link is a complete SDK at a
// non-default location without copying the toolchain.
func linkedGoSDK(ctx context.Context, goPath, directory string, environment []string) (string, error) {
	root, err := goEnvironmentValue(ctx, goPath, environment, "GOROOT")
	if err != nil {
		return "", err
	}
	link := filepath.Join(directory, "sdk space ž", "go")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return "", err
	}
	if err := os.Symlink(root, link); err != nil {
		return "", err
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(link, "bin", name), nil
}

func goEnvironmentValue(ctx context.Context, launcher string, environment []string, key string) (string, error) {
	value, err := probeExecutable(ctx, launcher, append(slices.Clone(environment), "GOTOOLCHAIN=local"), "env", key)
	if err != nil {
		return "", fmt.Errorf("%s env %s: %w", launcher, key, err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s env %s is empty", launcher, key)
	}
	return value, nil
}

// nativeDecoyGo returns a directory whose go launcher fails, for use as the
// first PATH entry.
func nativeDecoyGo(t *testing.T, directory string) string {
	t.Helper()
	c := qt.New(t)
	decoy := filepath.Join(directory, "decoy path")
	c.Assert(os.Mkdir(decoy, 0o700), qt.IsNil)
	name, content := "go", "#!/bin/sh\necho 'decoy go selected through PATH' >&2\nexit 97\n"
	if runtime.GOOS == "windows" {
		name, content = "go.bat", "@echo decoy go selected through PATH 1>&2\r\n@exit /b 97\r\n"
	}
	// #nosec G306 G703 -- The owned decoy must be executable to be selected.
	c.Assert(os.WriteFile(filepath.Join(decoy, name), []byte(content), 0o700), qt.IsNil)
	return decoy
}
