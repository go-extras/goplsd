package userdaemon

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

type fixtureManager struct {
	manager     *Manager
	running     bool
	registered  bool
	failVersion string
	starts      int
	job         string // the arguments of the job that launchd has loaded
	lingers     int    // how often launchd still lists the job after its end
}

func newFixtureManager(t *testing.T) *fixtureManager {
	t.Helper()
	c := qt.New(t)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	base := filepath.Join(parent, "install space ž % dollar$")
	source := filepath.Join(parent, "source")
	c.Assert(prepareParent(source), qt.IsNil)
	goName := "go"
	if runtime.GOOS == "windows" {
		goName += ".exe"
	}
	options := Options{InstallDir: base, ServiceDir: filepath.Join(parent, "services"), RuntimeDir: filepath.Join(parent, "runtime"), ConfigDir: filepath.Join(parent, "config"), Executable: filepath.Join(source, "goplsd"), Backend: filepath.Join(source, "gopls"), Manifest: filepath.Join(source, "backend.json"), Go: filepath.Join(source, goName), Environment: []string{"PATH=" + source}}
	for name, content := range map[string]string{"goplsd": "daemon-one", "gopls": "backend-one", "backend.json": "manifest-one", goName: "go-launcher"} {
		c.Assert(atomicPrivate(filepath.Join(source, name), []byte(content)), qt.IsNil)
		if name == goName {
			c.Assert(executableMode(filepath.Join(source, name)), qt.IsNil)
		}
	}
	m, err := New(options)
	c.Assert(err, qt.IsNil)
	fixture := &fixtureManager{manager: m}
	m.capture = func(_ context.Context, _ string, environment []string) ([]string, error) {
		return CapturedEnvironment(environment), nil
	}
	m.qualify = func(ctx context.Context, options Options) (Snapshot, error) {
		daemon, err := digestFile(ctx, options.Executable)
		if err != nil {
			return Snapshot{}, err
		}
		backend, err := digestFile(ctx, options.Backend)
		if err != nil {
			return Snapshot{}, err
		}
		manifest, err := digestFile(ctx, options.Manifest)
		if err != nil {
			return Snapshot{}, err
		}
		return Snapshot{ID: hash([]byte(daemon + backend + manifest)), DaemonSHA256: daemon, BackendSHA256: backend, ManifestSHA256: manifest, Version: daemon}, nil
	}
	m.probe = func(context.Context, string) error {
		if fixture.running {
			return nil
		}
		return errors.New("stopped")
	}
	m.shutdown = func(context.Context, string) error { fixture.running = false; return nil }
	m.runner = fixture.run
	return fixture
}

func (f *fixtureManager) run(_ context.Context, name string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	state, err := f.manager.load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	switch name {
	case "systemctl":
		if strings.Contains(joined, " show ") {
			return []byte("FragmentPath=" + definitionPath(state) + "\nActiveState=" + map[bool]string{true: "active", false: "inactive"}[f.running] + "\nLoadState=loaded\n"), nil
		}
		if len(args) > 1 && args[1] == "start" {
			return f.start(state)
		}
		if len(args) > 1 && args[1] == "stop" {
			f.running = false
		}
	case "launchctl":
		if args[0] == "print" {
			if strings.Contains(args[1], "/org.") {
				if !f.registered {
					if f.lingers == 0 {
						return nil, errors.New("no job")
					}
					f.lingers--
				}
				return []byte(f.job), nil
			}
			return []byte("gui domain"), nil
		}
		if args[0] == "bootstrap" || args[0] == "kickstart" {
			f.registered = true
			if args[0] == "bootstrap" {
				if err := f.bootstrap(args[2]); err != nil {
					return nil, err
				}
			}
			return f.start(state)
		}
		if args[0] == "bootout" {
			f.running, f.registered = false, false
		}
	case "schtasks.exe":
		if args[0] == "/Create" {
			f.registered = true
		}
		if args[0] == "/Query" {
			if !f.registered {
				return nil, errors.New("no task")
			}
			return decodeTaskOutput(f.manager.render(state)), nil
		}
		if args[0] == "/Run" {
			return f.start(state)
		}
		if args[0] == "/Delete" {
			f.registered = false
		}
	default:
		return nil, errors.New("unexpected service manager")
	}
	return nil, nil
}

// bootstrap reads the arguments as launchctl print shows them, one in a line.
func (f *fixtureManager) bootstrap(definition string) error {
	data, err := os.ReadFile(definition) // #nosec G304 G703 -- The fixture's own file.
	if err != nil {
		return err
	}
	var plist struct {
		Arguments []string `xml:"dict>array>string"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		return err
	}
	f.job = "arguments = {\n\t\t" + strings.Join(plist.Arguments, "\n\t\t") + "\n\t}\n"
	return nil
}

func (f *fixtureManager) start(state installation) ([]byte, error) {
	f.starts++
	if state.Active.ID == f.failVersion {
		return nil, errors.New("injected native activation failure")
	}
	f.running = true
	return nil, nil
}

func TestLifecycleImmutableUpdateRollbackAndPreservedRegistry(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	fixture := newFixtureManager(t)
	m := fixture.manager
	initial, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(initial.Installed, qt.IsTrue)
	c.Assert(initial.Ready, qt.IsFalse)
	_, err = m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	first := state.Active
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(fixture.running, qt.IsTrue)
	c.Assert(atomicPrivate(filepath.Join(state.ConfigDir, "registry.json"), []byte(`{"schemaVersion":2,"projects":[]}`)), qt.IsNil)
	c.Assert(os.WriteFile(m.options.Executable, []byte("daemon-two"), 0o600), qt.IsNil)
	updated, err := m.Update(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(updated.Ready, qt.IsTrue)
	c.Assert(updated.Previous, qt.Equals, first.Version)
	c.Assert(m.verifySnapshot(t.Context(), first), qt.IsNil)
	state, err = m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(state.Active.ID, qt.Not(qt.Equals), first.ID)
	second := state.Active
	rolledBack, err := m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(rolledBack.Version, qt.Equals, first.Version)
	c.Assert(rolledBack.Ready, qt.IsTrue)
	c.Assert(m.verifySnapshot(t.Context(), second), qt.IsNil)
	_, err = m.Uninstall(t.Context(), false)
	c.Assert(err, qt.IsNil)
	c.Assert(fixture.running, qt.IsFalse)
	_, err = readPrivate(filepath.Join(state.ConfigDir, "registry.json"), maxState)
	c.Assert(err, qt.IsNil)
	_, err = m.Uninstall(t.Context(), false)
	c.Assert(err, qt.IsNil)
}

func TestFailedActivationRestoresWorkingPreviousVersion(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	old, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(m.options.Executable, []byte("candidate-will-fail"), 0o600), qt.IsNil)
	candidate, err := m.qualify(t.Context(), m.options)
	c.Assert(err, qt.IsNil)
	f.failVersion = candidate.ID
	_, err = m.Update(t.Context())
	c.Assert(err, qt.ErrorMatches, ".*activation failed; previous version restored.*")
	restored, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(restored.Active, qt.Equals, old.Active)
	c.Assert(f.running, qt.IsTrue)
	c.Assert(m.checkDefinition(restored), qt.IsNil)
}

// The native refusal and upgrade tests inject the same failure into the real
// user manager. Here the fixture manager shows the injection reaches every
// platform's start request exactly once and recovery restarts the working one.
func TestInjectedStartFailureRestoresWorkingGeneration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	working, err := m.load()
	c.Assert(err, qt.IsNil)
	files := activationFiles(c, m, working)
	c.Assert(os.WriteFile(m.options.Executable, []byte("candidate-start-fails"), 0o600), qt.IsNil)
	injected := injectStartFailure(m, working.Active.ID)
	_, err = m.Update(t.Context())
	c.Assert(err, qt.ErrorIs, errInjectedStart)
	c.Assert(err, qt.ErrorMatches, "activation failed; previous version restored: .*")
	c.Assert(*injected, qt.Equals, 1)
	c.Assert(activationFiles(c, m, working), qt.DeepEquals, files)
	restored, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(restored, qt.DeepEquals, working)
	c.Assert(f.running, qt.IsTrue)
	// The injected request never reached the manager: one initial start and
	// one recovery start.
	c.Assert(f.starts, qt.Equals, 2)
	c.Assert(m.checkDefinition(restored), qt.IsNil)
}

func TestStartRequestSelectsOnlyServiceStarts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		command string
		args    []string
		start   bool
	}{
		{name: "systemd start", command: "systemctl", args: []string{"--user", "start", "label.service"}, start: true},
		{name: "systemd stop", command: "systemctl", args: []string{"--user", "stop", "label.service"}},
		{name: "systemd show", command: "systemctl", args: []string{"--user", "show", "label.service"}},
		{name: "launchd bootstrap", command: "launchctl", args: []string{"bootstrap", "gui/501", "label.plist"}, start: true},
		{name: "launchd kickstart", command: "launchctl", args: []string{"kickstart", "gui/501/label"}, start: true},
		{name: "launchd bootout", command: "launchctl", args: []string{"bootout", "gui/501/label"}},
		{name: "launchd print", command: "launchctl", args: []string{"print", "gui/501"}},
		{name: "task run", command: "schtasks.exe", args: []string{"/Run", "/TN", "label"}, start: true},
		{name: "task create", command: "schtasks.exe", args: []string{"/Create", "/TN", "label", "/XML", "task.xml", "/F"}},
		{name: "other command", command: "start", args: []string{"start"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(startRequest(test.command, test.args), qt.Equals, test.start)
		})
	}
}

// Lifecycle operations never migrate or rewrite the project registry, even
// one in a format this release cannot read.
func TestLifecycleLeavesUnsupportedRegistryBytes(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	registry := filepath.Join(state.ConfigDir, "registry.json")
	future := fmt.Appendf(nil, `{"version":%d,"projects":[]}`, project.SchemaVersion+1)
	c.Assert(atomicPrivate(registry, future), qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(m.options.Executable, []byte("daemon-two"), 0o600), qt.IsNil)
	_, err = m.Update(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Stop(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Uninstall(t.Context(), false)
	c.Assert(err, qt.IsNil)
	data, err := readPrivate(registry, maxState)
	c.Assert(err, qt.IsNil)
	c.Assert(data, qt.DeepEquals, future)
}

func TestInvalidCandidateDoesNotStopRunningService(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.IsNil)
	m.qualify = func(context.Context, Options) (Snapshot, error) { return Snapshot{}, errors.New("unsupported backend") }
	_, err = m.Update(t.Context())
	c.Assert(err, qt.ErrorMatches, "unsupported backend")
	c.Assert(f.running, qt.IsTrue)
	c.Assert(f.starts, qt.Equals, 1)
}

func TestUninstallRefusesModifiedDefinitionAndPurgeIsExplicit(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(atomicPrivate(filepath.Join(state.ConfigDir, "registry.json"), []byte("preserve")), qt.IsNil)
	c.Assert(atomicPrivate(filepath.Join(state.ConfigDir, "unrelated.txt"), []byte("unrelated")), qt.IsNil)
	c.Assert(atomicPrivate(definitionPath(state), []byte("foreign file")), qt.IsNil)
	_, err = m.Uninstall(t.Context(), true)
	c.Assert(err, qt.ErrorMatches, ".*refusing to overwrite or remove.*")
	c.Assert(m.writeDefinition(state), qt.IsNil)
	_, err = m.Uninstall(t.Context(), true)
	c.Assert(err, qt.IsNil)
	_, err = os.Stat(filepath.Join(state.ConfigDir, "registry.json"))
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	data, err := os.ReadFile(filepath.Join(state.ConfigDir, "unrelated.txt"))
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, "unrelated")
}

func TestFutureSchemaAndCorruptBinaryFailWithoutRewritingState(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	_, err := m.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := m.load()
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(m.binary(state.Active, "goplsd"), []byte("tampered"), 0o600), qt.IsNil)
	_, err = m.Start(t.Context())
	c.Assert(err, qt.ErrorMatches, ".*digest mismatch.*")
	state.Schema = 99
	data, err := json.Marshal(state)
	c.Assert(err, qt.IsNil)
	c.Assert(atomicPrivate(filepath.Join(m.options.InstallDir, stateName), data), qt.IsNil)
	_, err = m.Status(t.Context())
	c.Assert(err, qt.ErrorMatches, ".*schema, owner, platform, or location mismatch.*")
	after, err := os.ReadFile(filepath.Join(m.options.InstallDir, stateName))
	c.Assert(err, qt.IsNil)
	c.Assert(string(after), qt.Equals, string(data))
}

func TestDefinitionPreservesArgumentsAndConstrainedLifecycle(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	_, err := f.manager.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := f.manager.load()
	c.Assert(err, qt.IsNil)
	definition := f.manager.render(state)
	switch runtime.GOOS {
	case "linux":
		c.Assert(string(definition), qt.Contains, "Restart=on-failure")
		c.Assert(string(definition), qt.Contains, "StartLimitBurst=3")
		c.Assert(string(definition), qt.Contains, "%% dollar$$")
		c.Assert(string(definition), qt.Contains, "TimeoutStopSec=50")
	case "darwin", "windows":
		if runtime.GOOS == "windows" {
			c.Assert(definition[:2], qt.DeepEquals, []byte{0xff, 0xfe})
			definition = decodeTaskOutput(definition)
		}
		var document any
		c.Assert(xml.Unmarshal(definition, &document), qt.IsNil)
		if runtime.GOOS == "windows" {
			c.Assert(f.manager.checkTask(definition, state), qt.IsNil)
			const explicitDefault = "<RunLevel>LeastPrivilege</RunLevel>"
			exported := strings.Replace(string(definition), explicitDefault, "", 1)
			c.Assert(f.manager.checkTask([]byte(exported), state), qt.IsNil)
			elevated := strings.Replace(string(definition), explicitDefault, "<RunLevel>HighestAvailable</RunLevel>", 1)
			c.Assert(f.manager.checkTask([]byte(elevated), state), qt.ErrorMatches, "scheduled task differs.*")
		}
	}
	c.Assert(unitQuote(`a\b"$%`), qt.Equals, `"a\\b\"$$%%"`)
	c.Assert(windowsQuote(`C:\space end\`), qt.Equals, `"C:\space end\\"`)
}

func TestCapturedEnvironmentDoesNotPersistSecrets(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	got := CapturedEnvironment([]string{"PATH=/tools", "HOME=/home/test", "GITHUB_TOKEN=secret", "AWS_SECRET_ACCESS_KEY=secret", "GOPATH=/go"})
	c.Assert(got, qt.DeepEquals, []string{"GOPATH=/go", "HOME=/home/test", "PATH=/tools"})
}
