package userdaemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/service"
)

func TestCaptureGoEnvironmentImportsOnlyDocumentedSettings(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	goExecutable, environment, configured := isolatedGoEnvironment(t)

	got, err := CaptureGoEnvironment(t.Context(), goExecutable, append(environment,
		"GOPRIVATE=secret.example/*", "GONOSUMDB=secret.example/*", "ACCESS_TOKEN=secret"))
	c.Assert(err, qt.IsNil)
	values := environmentValues(got)
	for key, value := range configured {
		c.Check(values[key], qt.Equals, value)
	}
	for _, key := range []string{"GOENV", "GOPRIVATE", "GONOSUMDB", "ACCESS_TOKEN", "GOFLAGS"} {
		c.Check(values[key], qt.Equals, "", qt.Commentf("unexpected imported setting %s", key))
	}

	explicit := filepath.Join(t.TempDir(), "explicit-build-cache")
	got, err = CaptureGoEnvironment(t.Context(), goExecutable, append(environment, "GOCACHE="+explicit))
	c.Assert(err, qt.IsNil)
	values = environmentValues(got)
	c.Check(values["GOCACHE"], qt.Equals, explicit)
	c.Check(values["GOMODCACHE"], qt.Equals, configured["GOMODCACHE"])
	c.Check(values["GOPATH"], qt.Equals, configured["GOPATH"])
	_, err = CaptureGoEnvironment(t.Context(), goExecutable, append(environment, "GOCACHE=relative-cache"))
	c.Assert(err, qt.ErrorMatches, "explicit GOCACHE path is invalid")
}

func TestInstallPersistsGoEnvCachesForCleanLoginEnvironment(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	goExecutable, environment, configured := isolatedGoEnvironment(t)
	fixture := newFixtureManager(t)
	fixture.manager.options.Go = goExecutable
	fixture.manager.options.Environment = environment
	fixture.manager.capture = CaptureGoEnvironment
	disableArtifactStore := true
	fixture.manager.options.DisableArtifactStore = &disableArtifactStore

	_, err := fixture.manager.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := fixture.manager.load()
	c.Assert(err, qt.IsNil)
	values := environmentValues(state.Environment)
	for key, value := range configured {
		c.Check(values[key], qt.Equals, value)
	}
	c.Check(values["GOENV"], qt.Equals, "")
	c.Check(values[service.ArtifactStoreEnv], qt.Equals, "off")
	c.Check(state.Go, qt.Equals, goExecutable)
	// A login-service process uses only the saved environment. A disabled
	// GOENV proves it does not depend on reading the setup file a second time.
	data, err := probeExecutable(t.Context(), state.Go, append(slices.Clone(state.Environment), "GOENV=off", "GOTOOLCHAIN=local"),
		"env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE")
	c.Assert(err, qt.IsNil)
	var effective map[string]string
	c.Assert(json.Unmarshal([]byte(data), &effective), qt.IsNil)
	c.Check(effective, qt.DeepEquals, configured)

	updated := map[string]string{
		"GOPATH":     filepath.Join(t.TempDir(), "updated-go-path"),
		"GOMODCACHE": filepath.Join(t.TempDir(), "updated-module-cache"),
		"GOCACHE":    filepath.Join(t.TempDir(), "updated-build-cache"),
	}
	writeIsolatedGoEnvironment(t, goExecutable, environment, updated)
	fixture.manager.options.DisableArtifactStore = nil
	_, err = fixture.manager.Update(t.Context())
	c.Assert(err, qt.IsNil)
	state, err = fixture.manager.load()
	c.Assert(err, qt.IsNil)
	values = environmentValues(state.Environment)
	c.Check(values[service.ArtifactStoreEnv], qt.Equals, "off")
	for key, value := range updated {
		c.Check(values[key], qt.Equals, value)
	}
	c.Assert(state.PreviousEnvironment, qt.Not(qt.HasLen), 0)
	_, err = fixture.manager.Rollback(t.Context())
	c.Assert(err, qt.IsNil)
	state, err = fixture.manager.load()
	c.Assert(err, qt.IsNil)
	values = environmentValues(state.Environment)
	c.Check(values[service.ArtifactStoreEnv], qt.Equals, "off")
	for key, value := range configured {
		c.Check(values[key], qt.Equals, value)
	}

	disableArtifactStore = false
	fixture.manager.options.DisableArtifactStore = &disableArtifactStore
	_, err = fixture.manager.Update(t.Context())
	c.Assert(err, qt.IsNil)
	state, err = fixture.manager.load()
	c.Assert(err, qt.IsNil)
	c.Check(environmentValues(state.Environment)[service.ArtifactStoreEnv], qt.Equals, "")
}

// The native refusal test selects a copy of the SDK in a path with a space and
// a non-ASCII character. A copy must report its own GOROOT and the same
// version, and installation must record its launcher as selected. Only the
// parts that identify the SDK are copied here; the native test copies all of
// it and builds with it.
func TestCopiedGoSDKIsRecordedAsSelected(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	goExecutable, environment, configured := isolatedGoEnvironment(t)
	directory, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	copied, err := copiedGoSDK(t.Context(), goExecutable, directory, environment, "bin", filepath.Join("pkg", "tool"), "go.env", "VERSION")
	c.Assert(err, qt.IsNil)
	c.Assert(copied, qt.Contains, "sdk space ž")
	version, err := goEnvironmentValue(t.Context(), copied, environment, "GOVERSION")
	c.Assert(err, qt.IsNil)
	expected, err := goEnvironmentValue(t.Context(), goExecutable, environment, "GOVERSION")
	c.Assert(err, qt.IsNil)
	c.Assert(version, qt.Equals, expected)
	root, err := goEnvironmentValue(t.Context(), copied, environment, "GOROOT")
	c.Assert(err, qt.IsNil)
	c.Assert(root, qt.Equals, filepath.Dir(filepath.Dir(copied)))
	original, err := goEnvironmentValue(t.Context(), goExecutable, environment, "GOROOT")
	c.Assert(err, qt.IsNil)
	c.Assert(root, qt.Not(qt.Equals), original)
	output, err := probeExecutable(t.Context(), copied, append(slices.Clone(environment), "GOTOOLCHAIN=local", "GOENV=off"), "version")
	c.Assert(err, qt.IsNil)
	c.Assert(output, qt.Matches, `go version go.*\n`)

	fixture := newFixtureManager(t)
	fixture.manager.options.Go = copied
	fixture.manager.options.Environment = environment
	fixture.manager.capture = CaptureGoEnvironment
	_, err = fixture.manager.Install(t.Context())
	c.Assert(err, qt.IsNil)
	state, err := fixture.manager.load()
	c.Assert(err, qt.IsNil)
	c.Assert(state.Go, qt.Equals, copied)
	values := environmentValues(state.Environment)
	for key, value := range configured {
		c.Check(values[key], qt.Equals, value)
	}
}

func isolatedGoEnvironment(t *testing.T) (string, []string, map[string]string) {
	t.Helper()
	c := qt.New(t)
	goName := os.Getenv("GO")
	if goName == "" {
		goName = "go"
	}
	goExecutable, err := exec.LookPath(goName)
	c.Assert(err, qt.IsNil)
	goExecutable, err = filepath.Abs(goExecutable)
	c.Assert(err, qt.IsNil)

	base := t.TempDir()
	environment := CapturedEnvironment(os.Environ())
	environment = slices.DeleteFunc(environment, func(item string) bool {
		key, _, _ := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		return slices.Contains(capturedGoEnvironmentKeys, key)
	})
	environment = setEnvironment(environment, "PATH", filepath.Dir(goExecutable)+string(filepath.ListSeparator)+environmentValues(environment)["PATH"])
	if runtime.GOOS == "windows" {
		environment = setEnvironment(environment, "USERPROFILE", filepath.Join(base, "profile"))
		environment = setEnvironment(environment, "APPDATA", filepath.Join(base, "profile", "AppData", "Roaming"))
		environment = setEnvironment(environment, "LOCALAPPDATA", filepath.Join(base, "profile", "AppData", "Local"))
		environment = setEnvironment(environment, "TEMP", filepath.Join(base, "tmp"))
		environment = setEnvironment(environment, "TMP", filepath.Join(base, "tmp"))
	} else {
		environment = setEnvironment(environment, "HOME", filepath.Join(base, "home"))
		environment = setEnvironment(environment, "TMPDIR", filepath.Join(base, "tmp"))
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "TMPDIR"} {
		if value := environmentValues(environment)[key]; value != "" {
			c.Assert(os.MkdirAll(value, 0o700), qt.IsNil)
		}
	}
	// Disable telemetry in the fixture's private profile before any other Go
	// command can start a sidecar that outlives the command and races TempDir cleanup.
	_, err = probeExecutable(t.Context(), goExecutable, append(slices.Clone(environment), "GOTOOLCHAIN=local"), "telemetry", "off")
	c.Assert(err, qt.IsNil, qt.Commentf("disable telemetry in the isolated Go profile"))
	configured := map[string]string{
		"GOPATH":     filepath.Join(base, "go-path"),
		"GOMODCACHE": filepath.Join(base, "module-cache"),
		"GOCACHE":    filepath.Join(base, "build-cache"),
	}
	for _, value := range configured {
		c.Assert(os.MkdirAll(value, 0o700), qt.IsNil)
	}
	writeIsolatedGoEnvironment(t, goExecutable, environment, configured)
	return goExecutable, environment, configured
}

func writeIsolatedGoEnvironment(t *testing.T, goExecutable string, environment []string, configured map[string]string) {
	t.Helper()
	c := qt.New(t)
	for _, value := range configured {
		c.Assert(os.MkdirAll(value, 0o700), qt.IsNil)
	}
	args := []string{"env", "-w"}
	for _, key := range capturedGoEnvironmentKeys {
		args = append(args, key+"="+configured[key])
	}
	// #nosec G204 G702 -- The selected Go executable and all values belong to
	// this isolated test fixture; the command writes only its private GOENV file.
	command := exec.CommandContext(t.Context(), goExecutable, args...)
	command.Env = append(slices.Clone(environment), "GOTOOLCHAIN=local")
	output, err := command.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("write isolated Go environment: %s", output))
}
