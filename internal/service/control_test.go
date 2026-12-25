package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

type coldFactory struct{ opens atomic.Int32 }

func (f *coldFactory) Open(context.Context, manager.Spec, uint64, *watch.Set) (manager.Session, error) {
	f.opens.Add(1)
	return nil, failure(contract.CodeBackendFailure, errors.New("TOKEN=SECRET https://private.example /home/private/source"))
}

func testService(t *testing.T) (*Service, *coldFactory) {
	t.Helper()
	return testServiceWith(t, t.TempDir(), nil)
}

// testServiceWith keeps the service's directories and Go caches in base, so
// services that share base also share their index profiles.
func testServiceWith(t *testing.T, base string, persister *semanticindex.Persister) (*Service, *coldFactory) {
	t.Helper()
	return testServiceConfigured(t, base, func(config *Config) { config.persister = persister })
}

// testServiceConfigured is testServiceWith with configure applied to the
// test configuration before the service starts.
func testServiceConfigured(t *testing.T, base string, configure func(*Config)) (*Service, *coldFactory) {
	t.Helper()
	factory := &coldFactory{}
	return testServiceOf(t, base, factory, configure), factory
}

func testServiceOf(t *testing.T, base string, factory manager.Factory, configure func(*Config)) *Service {
	t.Helper()
	c := qt.New(t)
	environment := append([]string{}, os.Environ()...)
	environment = append(environment, "GOPATH="+filepath.Join(base, "go-path"), "GOMODCACHE="+filepath.Join(base, "module-cache"), "GOCACHE="+filepath.Join(base, "build-cache"))
	config := Config{RuntimeDir: filepath.Join(base, "run"), ConfigDir: filepath.Join(base, "config"), Go: testGo(t), Environment: environment, BackendIdentity: "qualified-test", Limits: manager.DefaultOptions(), Logger: slog.New(slog.NewJSONHandler(io.Discard, nil))}
	configure(&config)
	s, err := New(config, factory)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		c.Check(s.Close(ctx), qt.IsNil)
	})
	return s
}

func TestControlColdRegistryAndRedaction(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	root := t.TempDir()
	secret := "SECRET_PROJECT_NAME"
	request := Request{Version: 1, Operation: "project.add", Config: &project.Config{Name: secret, Root: root, Discovery: "none", Profiles: map[string]project.Profile{"default": {Env: map[string]string{"GOPRIVATE": "SECRET_DOMAIN"}}}}}
	added := s.Control(t.Context(), request)
	c.Assert(added.Error, qt.IsNil)
	p, ok := added.Result.(project.Project)
	c.Assert(ok, qt.IsTrue)
	c.Assert(p.ID, qt.Not(qt.Equals), "")
	listed := s.Control(t.Context(), Request{Version: 1, Operation: "project.list"})
	c.Assert(listed.Error, qt.IsNil)
	data, err := json.Marshal(listed)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "SECRET_DOMAIN")
	status := s.Control(t.Context(), Request{Version: 1, Operation: "support"})
	c.Assert(status.Error, qt.IsNil)
	data, err = json.Marshal(status)
	c.Assert(err, qt.IsNil)
	for _, seed := range []string{secret, root, "SECRET_DOMAIN"} {
		c.Assert(string(data), qt.Not(qt.Contains), seed)
	}
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	removed := s.Control(t.Context(), Request{Version: 1, Operation: "project.remove", ID: p.ID, Revision: p.Revision})
	c.Assert(removed.Error, qt.IsNil)
	_, err = os.Stat(root)
	c.Assert(err, qt.IsNil)
}

func TestAutomaticNonGoAndExplicitInvalid(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	root := t.TempDir()
	binding, err := s.Attach(t.Context(), bridge.Selection{CWD: root}, "client")
	c.Assert(err, qt.IsNil)
	c.Assert(binding, qt.IsNil)
	_, err = s.Attach(t.Context(), bridge.Selection{Root: root}, "client")
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeUnavailableRoot)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

func TestDoctorResolvesWithoutActivationOrCheckoutWrites(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	root := t.TempDir()
	module := []byte("module example.com/doctor\n\ngo 1.26.11\n")
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), module, 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "doctor.go"), []byte("package doctor\n"), 0o600), qt.IsNil)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none"}})
	c.Assert(added.Error, qt.IsNil)
	before, err := os.ReadDir(root)
	c.Assert(err, qt.IsNil)
	response := s.Control(t.Context(), Request{Version: 1, Operation: "doctor", Selection: bridge.Selection{Root: root}})
	c.Assert(response.Error, qt.IsNil)
	doctor, ok := response.Result.(Doctor)
	c.Assert(ok, qt.IsTrue)
	c.Assert(doctor.Healthy, qt.IsTrue, qt.Commentf("doctor: %#v", doctor))
	c.Assert(doctor.Context, qt.IsNotNil)
	c.Assert(doctor.Context.Profile.ShardReason, qt.Not(qt.Equals), "")
	after, err := os.ReadDir(root)
	c.Assert(err, qt.IsNil)
	c.Assert(after, qt.HasLen, len(before))
	// #nosec G304 -- Reads the fixed file just created in this test's owned temporary directory.
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, string(module))
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
	choices, err := s.Choices(t.Context(), "")
	c.Assert(err, qt.IsNil)
	c.Assert(choices, qt.HasLen, 1)
	_, err = s.resolve(t.Context(), bridge.Selection{Roots: []string{watch.PathURI(root), watch.PathURI(t.TempDir())}})
	selection, ok := errors.AsType[*bridge.SelectionError](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(selection.Available, qt.HasLen, 1)
}

func TestDoctorDistinguishesSDKCacheAndOfflineModuleFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		profile     project.Profile
		source      string
		wantCode    contract.Code
		remediation string
	}{
		{
			name:        "invalid SDK selection",
			profile:     project.Profile{Go: filepath.Join(t.TempDir(), "missing-go")},
			wantCode:    contract.CodeInvalidConfiguration,
			remediation: "explicit Go executable",
		},
		{
			name: "unavailable cache path",
			profile: project.Profile{Env: map[string]string{
				"GOCACHE": filepath.Join(t.TempDir(), "not-directory", "cache"),
			}},
			wantCode:    contract.CodeCacheUnavailable,
			remediation: "cache volume",
		},
		{
			name:        "module inputs absent from offline cache",
			source:      "package doctor\nimport _ \"example.invalid/private-module\"\n",
			wantCode:    contract.CodeModuleInputsUnavailable,
			remediation: "GOMODCACHE",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			s, factory := testService(t)
			root := t.TempDir()
			if test.wantCode == contract.CodeCacheUnavailable {
				blocked := filepath.Dir(test.profile.Env["GOCACHE"])
				c.Assert(os.WriteFile(blocked, []byte("file"), 0o600), qt.IsNil)
			}
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/doctor-failure\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
			if test.source != "" {
				c.Assert(os.WriteFile(filepath.Join(root, "doctor.go"), []byte(test.source), 0o600), qt.IsNil)
			}
			config := &project.Config{Root: root, Discovery: "none"}
			if test.profile.Go != "" || test.profile.Env != nil {
				config.Profiles = map[string]project.Profile{"default": test.profile}
			}
			added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: config})
			c.Assert(added.Error, qt.IsNil)
			response := s.Control(t.Context(), Request{Version: 1, Operation: "doctor", Selection: bridge.Selection{Root: root}})
			c.Assert(response.Error, qt.IsNil)
			doctor, ok := response.Result.(Doctor)
			c.Assert(ok, qt.IsTrue)
			c.Assert(doctor.Healthy, qt.IsFalse)
			c.Assert(doctor.Error, qt.IsNotNil)
			c.Assert(doctor.Error.Code, qt.Equals, test.wantCode)
			c.Assert(doctor.Remediation, qt.Contains, test.remediation)
			data, err := json.Marshal(struct {
				Error       *contract.Failure `json:"error"`
				Remediation string            `json:"remediation"`
			}{doctor.Error, doctor.Remediation})
			c.Assert(err, qt.IsNil)
			c.Assert(string(data), qt.Not(qt.Contains), root)
			c.Assert(string(data), qt.Not(qt.Contains), "private-module")
			c.Assert(factory.opens.Load(), qt.Equals, int32(0))
		})
	}
}

func testGo(t *testing.T) string {
	t.Helper()
	configured := os.Getenv("GO")
	if configured == "" {
		configured = "go"
	}
	c := qt.New(t)
	path, err := exec.LookPath(configured)
	c.Assert(err, qt.IsNil)
	path, err = filepath.Abs(path)
	c.Assert(err, qt.IsNil)
	return path
}

func TestObservabilityHasFixedCardinalityAndSafeFailures(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var logs strings.Builder
	observer := NewObserver(slog.New(slog.NewJSONHandler(&logs, nil)))
	secret := "SECRET /home/private https://token:password@example.invalid code fragment"
	for i := range 10000 {
		observer.Request("generated-request", "generated-client", "tools/call", manager.Metadata{}, time.Duration(i)*time.Microsecond, errors.New(secret))
	}
	metrics := observer.Snapshot()
	c.Assert(metrics.Requests.Count, qt.Equals, uint64(10000))
	c.Assert(metrics.RequestFailures, qt.Equals, uint64(10000))
	c.Assert(metrics.Requests.Buckets, qt.HasLen, 9)
	c.Assert(logs.String(), qt.Not(qt.Contains), secret)
	data, err := json.Marshal(metrics)
	c.Assert(err, qt.IsNil)
	c.Assert(len(data) < 600, qt.IsTrue)
}

func TestUpgradeAdmissionWaitsAndRecovers(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	finish, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.pauseAdmission(ctx)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	second, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	second()
	finish()
	resume, err := s.pauseAdmission(t.Context())
	c.Assert(err, qt.IsNil)
	_, err = s.admitOperation(t.Context())
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeNotReady)
	resume()
	again, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	again()
}

func TestContextCachePreservesResidentAndAttaching(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	resident := workspace.Context{ID: "resident", ProjectID: "project", Root: t.TempDir()}
	_, err := s.manager.Acquire(t.Context(), manager.Spec{Key: resident.ID, ContextID: resident.ID, ProjectID: resident.ProjectID, Root: resident.Root, ShardKey: "shard"}, "client", 0)
	c.Assert(err, qt.IsNotNil)
	c.Assert(s.manager.Status().Contexts, qt.HasLen, 1)
	c.Assert(s.remember(resident), qt.IsNil)
	pending := workspace.Context{ID: "pending"}
	release, err := s.holdResolution(pending)
	c.Assert(err, qt.IsNil)
	defer release()
	for i := range maxContextRecords - 2 {
		id := "cold-" + strconv.Itoa(i)
		s.contexts[id] = ContextRecord{Context: workspace.Context{ID: id}, Used: time.Now().Add(time.Duration(i) * time.Second)}
	}
	c.Assert(s.remember(workspace.Context{ID: "new"}), qt.IsNil)
	c.Assert(s.contexts, qt.HasLen, maxContextRecords)
	c.Assert(s.contexts[resident.ID].Context.ID, qt.Equals, resident.ID)
	c.Assert(s.contexts[pending.ID].Pins, qt.Equals, 1)
	_, cold := s.contexts["cold-0"]
	c.Assert(cold, qt.IsFalse)

	// The manager remains the authority even if a resolution record is absent.
	delete(s.contexts, resident.ID)
	_, err = s.detach(t.Context(), resident.ProjectID, "registration_removed")
	c.Assert(err, qt.IsNil)
	c.Assert(s.manager.Status().Contexts, qt.HasLen, 0)
}

func TestContextCacheForgetsRemovedRoots(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	existing := t.TempDir()
	gone := filepath.Join(t.TempDir(), "gone")
	c.Assert(os.Mkdir(gone, 0o700), qt.IsNil)
	resident := workspace.Context{ID: "resident", ProjectID: "project", Root: gone}
	_, err := s.manager.Acquire(t.Context(), manager.Spec{Key: resident.ID, ContextID: resident.ID, ProjectID: resident.ProjectID, Root: resident.Root, ShardKey: "shard"}, "client", 0)
	c.Assert(err, qt.IsNotNil)
	c.Assert(s.manager.Status().Contexts, qt.HasLen, 1)
	c.Assert(s.remember(resident), qt.IsNil)
	pinned := workspace.Context{ID: "pinned", Root: gone}
	release, err := s.holdResolution(pinned)
	c.Assert(err, qt.IsNil)
	defer release()
	c.Assert(s.remember(workspace.Context{ID: "present", Root: existing}), qt.IsNil)
	c.Assert(s.remember(workspace.Context{ID: "removed", Root: gone}), qt.IsNil)
	c.Assert(os.Remove(gone), qt.IsNil)

	s.forgetRemovedRoots()
	c.Assert(slices.Sorted(maps.Keys(s.contexts)), qt.DeepEquals, []string{"pinned", "present", "resident"})
	_, err = s.selectResolution(t.Context(), bridge.Selection{ContextID: "removed"})
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeUnknownContext)
}

func TestContextCacheRefusesEvictingPinnedRecords(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	for i := range maxContextRecords {
		id := strconv.Itoa(i)
		s.contexts[id] = ContextRecord{Context: workspace.Context{ID: id}, Pins: 1}
	}
	c.Assert(s.remember(workspace.Context{ID: "0"}), qt.IsNil)
	c.Assert(s.contexts["0"].Pins, qt.Equals, 1)
	err := s.remember(workspace.Context{ID: "new"})
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeResourceExhausted)
	c.Assert(s.contexts, qt.HasLen, maxContextRecords)
}
