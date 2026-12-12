package userdaemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/localipc"
)

func TestNativeInstalledEngineWithoutBackend(t *testing.T) {
	if os.Getenv("GOPLSD_TEST_PLATFORM_LIFECYCLE") != "1" {
		t.Skip("native user-service lifecycle qualification not requested")
	}
	c := qt.New(t)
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	parent, err := filepath.EvalSymlinks(os.TempDir())
	c.Assert(err, qt.IsNil)
	runtimeDir := filepath.Join(parent, "gde-"+rand.Text()[:10])
	c.Assert(localipc.Prepare(runtimeDir), qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(runtimeDir), qt.IsNil) })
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
		c.Assert(files, qt.HasLen, 1)
		c.Assert(files[0].Name(), qt.Equals, filepath.Base(status.Executable))
		nativeSemantic(t, ctx, binary, runtimeDir, root)
		var reply struct {
			Result struct {
				Backend struct {
					Engine   string `json:"engine"`
					Sessions struct {
						Opened int `json:"opened"`
					} `json:"sessions"`
				} `json:"backendProcesses"`
			} `json:"result"`
		}
		c.Assert(json.Unmarshal(invoke("status", "--runtime-dir", runtimeDir, "--json"), &reply), qt.IsNil)
		c.Assert(reply.Result.Backend.Engine, qt.Equals, "embedded")
		c.Assert(reply.Result.Backend.Sessions.Opened > 0, qt.IsTrue)
	}

	first := daemon("install", "--engine", "--executable", binary, "--go", goPath,
		"--runtime-dir", runtimeDir, "--service-dir", filepath.Join(base, "services"), "--config-dir", configDir)
	c.Assert(first.Ready, qt.IsFalse)
	started := daemon("start")
	invoke("project", "add", "--root", root, "--discovery", "none", "--runtime-dir", runtimeDir)
	checkEngine(started, false)

	updated := daemon("update", "--engine", "--share-packages", "--executable", binary, "--go", goPath)
	c.Assert(updated.Executable, qt.Not(qt.Equals), first.Executable)
	checkEngine(updated, true)
	rolledBack := daemon("rollback")
	c.Assert(rolledBack.Executable, qt.Equals, first.Executable)
	checkEngine(rolledBack, false)
}
