package userdaemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
)

func TestNativeInstalledEngineWithoutBackend(t *testing.T) {
	if os.Getenv("GOPLSD_TEST_PLATFORM_LIFECYCLE") != "1" {
		t.Skip("native user-service lifecycle qualification not requested")
	}
	c := qt.New(t)
	binary, goPath := nativeEngineLifecycleInputs(c)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	candidateDigest, err := digestFile(ctx, binary)
	c.Assert(err, qt.IsNil)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gde-"+rand.Text()[:10])
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(testdir.Remove(runtimeDir), qt.IsNil) })
	installDir := filepath.Join(base, "install")
	configDir := filepath.Join(base, "config")
	root := filepath.Join(base, "workspace")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/lifecycle\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "api.go"), []byte(nativeLifecycleSource), 0o600), qt.IsNil)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 60*time.Second)
		defer stop()
		data, err := nativeCLI(cleanup, binary, "daemon", "uninstall", "--install-dir", installDir)
		c.Check(err, qt.IsNil, qt.Commentf("%s", data))
	})
	invoke := func(args ...string) []byte {
		t.Helper()
		data, err := nativeCLI(ctx, binary, args...)
		c.Assert(err, qt.IsNil, qt.Commentf("%v: %s", args, data))
		return data
	}
	daemon := func(operation string, options ...string) Status {
		t.Helper()
		args := []string{"daemon", operation, "--install-dir", installDir, "--json"}
		var status Status
		c.Assert(json.Unmarshal(invoke(append(args, options...)...), &status), qt.IsNil)
		return status
	}
	checkEngine := func(status Status, sharing bool) {
		t.Helper()
		c.Assert(status.Ready, qt.IsTrue)
		c.Assert(status.Engine, qt.IsTrue)
		c.Assert(status.SharePackages, qt.Equals, sharing)
		// #nosec G304 G703 -- Inspects the immutable version below the test installation.
		files, err := os.ReadDir(filepath.Dir(status.Executable))
		c.Assert(err, qt.IsNil)
		c.Assert(fileNames(files), qt.DeepEquals, []string{definitionRevisionName, filepath.Base(status.Executable)})
		installedDigest, err := digestFile(ctx, status.Executable)
		c.Assert(err, qt.IsNil)
		c.Assert(installedDigest, qt.Equals, candidateDigest)
		verifyInstalledDownload(t, ctx, status.Executable)
		nativeSemantic(t, ctx, binary, runtimeDir, root)
		var reply struct {
			Result struct {
				Identity string         `json:"backend"`
				Manager  manager.Status `json:"manager"`
				Backend  struct {
					Engine   string `json:"engine"`
					Sessions struct {
						Opened int `json:"opened"`
					} `json:"sessions"`
				} `json:"backendProcesses"`
			} `json:"result"`
		}
		c.Assert(json.Unmarshal(invoke("status", "--runtime-dir", runtimeDir, "--json"), &reply), qt.IsNil)
		want := manager.DefaultOptions()
		if sharing {
			want = manager.SharedOptions()
		}
		c.Assert(reply.Result.Manager.Limits.MaxContexts, qt.Equals, want.MaxContexts)
		c.Assert(reply.Result.Manager.Limits.MaxInitializations, qt.Equals, want.MaxInitializations)
		c.Assert(strings.HasSuffix(reply.Result.Identity, ":sha256:"+candidateDigest), qt.IsTrue)
		c.Assert(reply.Result.Backend.Engine, qt.Equals, "embedded")
		c.Assert(reply.Result.Backend.Sessions.Opened > 0, qt.IsTrue)
	}

	first := daemon("install", "--executable", binary, "--go", goPath,
		"--runtime-dir", runtimeDir, "--service-dir", filepath.Join(base, "services"), "--config-dir", configDir)
	c.Assert(first.Ready, qt.IsFalse)
	started := daemon("start")
	invoke("project", "add", "--root", root, "--discovery", "none", "--runtime-dir", runtimeDir)
	checkEngine(started, true)
	launcher, _ := nativeJob(t, ctx, installDir)

	updated := daemon("update", "--share-packages=false", "--executable", binary, "--go", goPath)
	c.Assert(updated.Executable, qt.Not(qt.Equals), first.Executable)
	checkEngine(updated, false)
	program, _ := nativeJob(t, ctx, installDir)
	c.Assert(program, qt.Equals, launcher)
	rolledBack := daemon("rollback")
	c.Assert(rolledBack.Executable, qt.Equals, first.Executable)
	checkEngine(rolledBack, true)
	program, _ = nativeJob(t, ctx, installDir)
	c.Assert(program, qt.Equals, launcher)
}

// TestNativePreviousReleaseEngineUpgrade exercises the installed service
// across the native-to-embedded transition and its rollback to the same
// immutable predecessor. The package verifier supplies both executables.
func TestNativePreviousReleaseEngineUpgrade(t *testing.T) {
	if os.Getenv("GOPLSD_TEST_PLATFORM_LIFECYCLE") != "1" || os.Getenv("GOPLSD_TEST_ENGINE_UPGRADE") != "1" {
		t.Skip("standalone previous-release upgrade not requested")
	}
	c := qt.New(t)
	binary, goPath := nativeEngineLifecycleInputs(c)
	previous, previousBackend := previousReleaseInputs(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	candidateDigest, err := digestFile(ctx, binary)
	c.Assert(err, qt.IsNil)

	n := newNativeInstallation(t, ctx, goPath, map[string]project.Profile{"default": {}}, binary, previous)
	old := n.install(previous, previousBackend)
	if expected := os.Getenv("GOPLSD_TEST_PREVIOUS_VERSION"); expected != "" {
		c.Assert(strings.HasPrefix(old.Version, "goplsd "+expected+" "), qt.IsTrue, qt.Commentf("previous release reports %q", old.Version))
	}
	previousIdentity := n.running(previous, previousBackend)
	n.answers(previous, false)
	n.registered(previous)
	registry := n.registry()

	n.run(binary, "daemon", "update", "--install-dir", n.installDir,
		"--executable", binary, "--go", goPath, "--json")
	upgraded := n.status(binary)
	c.Assert(upgraded.Executable, qt.Not(qt.Equals), old.Executable)
	c.Assert(upgraded.Previous, qt.Equals, old.Version)
	// #nosec G304 G703 -- Inspects the immutable generation below this test's installation.
	files, err := os.ReadDir(filepath.Dir(upgraded.Executable))
	c.Assert(err, qt.IsNil)
	c.Assert(fileNames(files), qt.DeepEquals, []string{definitionRevisionName, filepath.Base(upgraded.Executable)})
	installedDigest, err := digestFile(ctx, upgraded.Executable)
	c.Assert(err, qt.IsNil)
	c.Assert(installedDigest, qt.Equals, candidateDigest)
	verifyInstalledDownload(t, ctx, upgraded.Executable)

	checkEngine := func() {
		t.Helper()
		status := n.status(binary)
		c.Assert(status.Ready, qt.IsTrue, qt.Commentf("recovery status: %s", status.Recovery))
		c.Assert(status.Engine, qt.IsTrue)
		c.Assert(status.SharePackages, qt.IsTrue)
		c.Assert(status.Executable, qt.Equals, upgraded.Executable)
		c.Assert(status.Go, qt.Equals, goPath)
		n.answers(binary, false)
		n.registered(binary)
		c.Assert(n.registry(), qt.DeepEquals, registry)
		var reply struct {
			Result struct {
				InstanceID string `json:"instanceId"`
				Backend    string `json:"backend"`
				Processes  struct {
					Engine   string `json:"engine"`
					Sessions struct {
						Opened int `json:"opened"`
					} `json:"sessions"`
				} `json:"backendProcesses"`
			} `json:"result"`
		}
		c.Assert(json.Unmarshal(n.run(binary, "status", "--runtime-dir", n.runtimeDir, "--json"), &reply), qt.IsNil)
		c.Assert(reply.Result.InstanceID, qt.Equals, n.label)
		c.Assert(strings.HasPrefix(reply.Result.Backend, "embedded:"), qt.IsTrue)
		c.Assert(strings.HasSuffix(reply.Result.Backend, ":sha256:"+candidateDigest), qt.IsTrue)
		c.Assert(reply.Result.Processes.Engine, qt.Equals, "embedded")
		c.Assert(reply.Result.Processes.Sessions.Opened > 0, qt.IsTrue)
	}
	checkEngine()
	n.run(binary, "daemon", "stop", "--install-dir", n.installDir, "--json")
	c.Assert(stoppedLocks(n.runtimeDir), qt.IsNil)
	n.run(binary, "daemon", "start", "--install-dir", n.installDir, "--json")
	checkEngine()

	n.run(binary, "daemon", "rollback", "--install-dir", n.installDir, "--json")
	restored := n.status(previous)
	c.Assert(restored.Ready, qt.IsTrue)
	c.Assert(restored.Executable, qt.Equals, old.Executable)
	c.Assert(restored.Version, qt.Equals, old.Version)
	c.Assert(restored.Previous, qt.Equals, upgraded.Version)
	c.Assert(restored.Go, qt.Equals, goPath)
	c.Assert(n.running(previous, previousBackend), qt.Equals, previousIdentity)
	n.answers(previous, false)
	n.registered(previous)
	c.Assert(n.registry(), qt.DeepEquals, registry)

	n.run(previous, "daemon", "uninstall", "--install-dir", n.installDir, "--json")
	n.installed = false
	c.Assert(stoppedLocks(n.runtimeDir), qt.IsNil)
	_, err = os.Stat(old.Definition)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(n.registry(), qt.DeepEquals, registry)
}

func nativeEngineLifecycleInputs(c *qt.C) (string, string) {
	binary := os.Getenv("GOPLSD_TEST_GOPLSD")
	if binary == "" {
		binary = os.Getenv("GOPLSD_TEST_BINARY")
	}
	c.Assert(filepath.IsAbs(binary), qt.IsTrue)
	goPath := os.Getenv("GO")
	if goPath == "" {
		var err error
		goPath, err = exec.LookPath("go")
		c.Assert(err, qt.IsNil)
	}
	return binary, goPath
}

func fileNames(files []os.DirEntry) []string {
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = file.Name()
	}
	return names
}
