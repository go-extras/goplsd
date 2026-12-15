package userdaemon

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// TestNativePreviousReleaseUpgrade installs an extracted previous release
// package with its own CLI, registers the fixture and requires correct
// answers. It then survives one injected activation failure, updates in place
// to the candidate, restarts, rolls back and replays the same probes against
// the previous release. After each step the running broker must report the
// expected release's backend identity, which matters most where no indexed
// probe runs. Release qualification selects the previous package
// from the pinned record; a target without one reports why the cell did not run.
func TestNativePreviousReleaseUpgrade(t *testing.T) {
	binary, backend, goPath := nativeLifecycleInputs(t)
	c := qt.New(t)
	previous, previousBackend := previousReleaseInputs(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	previousDigest, err := digestFile(ctx, previous)
	c.Assert(err, qt.IsNil)
	candidateDigest, err := digestFile(ctx, binary)
	c.Assert(err, qt.IsNil)
	c.Assert(previousDigest, qt.Not(qt.Equals), candidateDigest, qt.Commentf("the previous release must be a different build"))

	// v0.1.0 indexes only the linux/amd64 target, which both releases analyze
	// on any host. Indexed probes run where the lifecycle test runs them.
	indexed := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	profiles := map[string]project.Profile{"default": {}}
	if indexed {
		profiles["index"] = project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	}
	n := newNativeInstallation(t, ctx, goPath, profiles, binary, previous)
	old := n.install(previous, previousBackend)
	if expected := os.Getenv("GOPLSD_TEST_PREVIOUS_VERSION"); expected != "" {
		c.Assert(strings.HasPrefix(old.Version, "goplsd "+expected+" "), qt.IsTrue, qt.Commentf("installed previous release reports %q", old.Version))
	}
	n.answers(previous, indexed)
	previousIdentity := n.running(previous, previousBackend)
	registry := n.registry()
	n.registered(previous)

	// An older executable can run a native installation and still lack
	// support for the embedded snapshot format. Refuse it before draining.
	if _, err := nativeCLI(ctx, previous, "daemon", "run", "--check-engine-install"); err != nil {
		data, err := nativeCLI(ctx, binary, "daemon", "update", "--install-dir", n.installDir,
			"--engine", "--executable", previous, "--go", goPath)
		c.Assert(err, qt.IsNotNil, qt.Commentf("%s", data))
		c.Assert(string(data), qt.Contains, "does not support installed engine mode")
		n.unchanged(previous, old)
		c.Assert(n.running(previous, previousBackend), qt.Equals, previousIdentity)
	}

	// A failed activation of the candidate leaves the previous release running.
	n.failActivation(binary, backend, backend+".manifest.json")
	n.unchanged(previous, old)
	n.running(previous, previousBackend)
	n.answers(previous, indexed)

	n.run(binary, "daemon", "update", "--install-dir", n.installDir, "--executable", binary, "--backend", backend, "--backend-manifest", backend+".manifest.json", "--go", goPath, "--json")
	upgraded := n.status(binary)
	c.Assert(upgraded.Ready, qt.IsTrue)
	c.Assert(upgraded.Executable, qt.Not(qt.Equals), old.Executable)
	c.Assert(upgraded.Version, qt.Not(qt.Equals), old.Version)
	c.Assert(upgraded.Previous, qt.Equals, old.Version)
	c.Assert(upgraded.Go, qt.Equals, goPath)
	verifyNativeInstalledAuthentication(t, ctx, upgraded.Executable)
	c.Assert(n.running(binary, backend), qt.Not(qt.Equals), previousIdentity)
	nativeSemantic(t, ctx, binary, n.runtimeDir, n.root)
	if indexed {
		nativeIndexedArtifact(t, ctx, binary, n.runtimeDir, n.root, false)
	}
	n.registered(binary)
	c.Assert(n.registry(), qt.DeepEquals, registry)

	// A restart keeps the registration and profile, and restores the
	// candidate's own persisted artifact instead of type-checking again.
	n.run(binary, "daemon", "stop", "--install-dir", n.installDir, "--json")
	c.Assert(stoppedLocks(n.runtimeDir), qt.IsNil)
	n.run(binary, "daemon", "start", "--install-dir", n.installDir, "--json")
	n.running(binary, backend)
	nativeSemantic(t, ctx, binary, n.runtimeDir, n.root)
	if indexed {
		nativeIndexedArtifact(t, ctx, binary, n.runtimeDir, n.root, true)
	}
	n.registered(binary)
	c.Assert(n.registry(), qt.DeepEquals, registry)

	n.run(binary, "daemon", "rollback", "--install-dir", n.installDir, "--json")
	restored := n.status(previous)
	c.Assert(restored.Ready, qt.IsTrue)
	c.Assert(restored.Executable, qt.Equals, old.Executable)
	c.Assert(restored.Version, qt.Equals, old.Version)
	c.Assert(restored.Previous, qt.Equals, upgraded.Version)
	c.Assert(restored.Go, qt.Equals, goPath)
	c.Assert(n.running(previous, previousBackend), qt.Equals, previousIdentity)
	n.answers(previous, indexed)
	n.registered(previous)
	c.Assert(n.registry(), qt.DeepEquals, registry)

	// The previous release's documented uninstall removes only the service.
	n.run(previous, "daemon", "uninstall", "--install-dir", n.installDir, "--json")
	n.installed = false
	c.Assert(stoppedLocks(n.runtimeDir), qt.IsNil)
	_, err = os.Stat(old.Definition)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(n.registry(), qt.DeepEquals, registry)
}

func previousReleaseInputs(t *testing.T, c *qt.C) (string, string) {
	t.Helper()
	if reason := os.Getenv("GOPLSD_TEST_PREVIOUS_UNAVAILABLE"); reason != "" {
		t.Skipf("previous-release upgrade cell not run: %s", reason)
	}
	previous := os.Getenv("GOPLSD_TEST_PREVIOUS_GOPLSD")
	previousBackend := os.Getenv("GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS")
	if previous == "" && previousBackend == "" {
		// Qualification always passes a package or the reason for its absence;
		// receiving neither means the selection was lost, not that it is absent.
		c.Assert(os.Getenv("GOPLSD_TEST_PREVIOUS_REQUIRED"), qt.Equals, "", qt.Commentf("the previous-release selection did not reach the test"))
		t.Skip("previous-release upgrade not requested: set GOPLSD_TEST_PREVIOUS_GOPLSD and GOPLSD_TEST_PREVIOUS_PRIVATE_GOPLS to an extracted previous package")
	}
	c.Assert(filepath.IsAbs(previous) && filepath.IsAbs(previousBackend), qt.IsTrue, qt.Commentf("both packaged binaries of the previous release must be selected"))
	return previous, previousBackend
}

// registered requires exactly the fixture registration, with the registered
// profile names and build targets, from the running service.
func (n *nativeInstallation) registered(binary string) {
	n.t.Helper()
	var listed struct {
		Result []project.Project `json:"result"`
	}
	n.c.Assert(json.Unmarshal(n.run(binary, "project", "list", "--runtime-dir", n.runtimeDir, "--json"), &listed), qt.IsNil)
	n.c.Assert(listed.Result, qt.HasLen, 1)
	registered := listed.Result[0]
	n.c.Assert(registered.Root, qt.Equals, n.root)
	n.c.Assert(registered.Available, qt.IsTrue)
	n.c.Assert(slices.Sorted(maps.Keys(registered.Profiles)), qt.DeepEquals, slices.Sorted(maps.Keys(n.profiles)))
	for name, profile := range registered.Profiles {
		expected := n.profiles[name]
		n.c.Assert([]string{profile.GOOS, profile.GOARCH, profile.CGO, profile.GOWORK}, qt.DeepEquals, []string{expected.GOOS, expected.GOARCH, expected.CGO, expected.GOWORK}, qt.Commentf("profile %s", name))
	}
}
