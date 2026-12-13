package backend

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

type releaseFixture struct {
	Release       Release         `json:"release"`
	VersionOutput string          `json:"versionOutput"`
	BuildInfo     debug.BuildInfo `json:"buildInfo"`
}

func loadReleaseFixture(t *testing.T, version string) releaseFixture {
	t.Helper()
	c := qt.New(t)
	// #nosec G304 -- version comes from the checked-in supported-release matrix, not user input.
	data, err := os.ReadFile(filepath.Join("testdata", "releases", version+".json"))
	c.Assert(err, qt.IsNil)
	var fixture releaseFixture
	c.Assert(json.Unmarshal(data, &fixture), qt.IsNil)
	return fixture
}

func TestSupportedReleaseMatrix(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	releases := SupportedReleases()
	c.Assert(len(releases) > 0, qt.IsTrue)
	entries, err := os.ReadDir(filepath.Join("testdata", "releases"))
	c.Assert(err, qt.IsNil)
	var actualFiles, expectedFiles []string
	for _, entry := range entries {
		c.Assert(entry.IsDir(), qt.IsFalse)
		actualFiles = append(actualFiles, entry.Name())
	}
	for _, release := range releases {
		expectedFiles = append(expectedFiles, release.Version+".json")
	}
	slices.Sort(expectedFiles)
	c.Assert(actualFiles, qt.DeepEquals, expectedFiles)
	for _, release := range releases {
		t.Run(release.Version, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := loadReleaseFixture(t, release.Version)
			c.Assert(fixture.Release, qt.Equals, release)
			selected, err := LookupRelease(release.Version)
			c.Assert(err, qt.IsNil)
			c.Assert(selected, qt.Equals, release)
			selected, err = qualifyBuild(&fixture.BuildInfo)
			c.Assert(err, qt.IsNil)
			c.Assert(selected, qt.Equals, release)
			selected, err = parseVersionOutput(fixture.VersionOutput)
			c.Assert(err, qt.IsNil)
			c.Assert(selected, qt.Equals, release)
		})
	}
	releases[0].Version = "mutated"
	c.Assert(SupportedReleases()[0].Version, qt.Not(qt.Equals), "mutated")
}

func TestVersionOutputPolicy(t *testing.T) {
	t.Parallel()
	fixture := loadReleaseFixture(t, "v0.24.0")
	tests := []struct {
		name   string
		output string
		valid  bool
	}{
		{name: "audited release", output: fixture.VersionOutput, valid: true},
		{name: "CRLF", output: strings.TrimSuffix(fixture.VersionOutput, "\n") + "\r\n", valid: true},
		{name: "EOF after version", output: strings.TrimSuffix(fixture.VersionOutput, "\n"), valid: true},
		{name: "empty", output: ""},
		{name: "missing version", output: goplsModulePath + "\n"},
		{name: "other tool", output: "gopls v0.24.0\n"},
		{name: "prefix banner", output: "welcome\n" + fixture.VersionOutput},
		{name: "suffix banner", output: fixture.VersionOutput + "welcome\n"},
		{name: "extra newline", output: fixture.VersionOutput + "\n"},
		{name: "leading whitespace", output: " " + fixture.VersionOutput},
		{name: "trailing whitespace", output: goplsModulePath + " v0.24.0 \n"},
		{name: "development", output: goplsModulePath + " (devel)\n"},
		{name: "prerelease", output: goplsModulePath + " v0.24.0-pre.1\n"},
		{name: "newer patch untested", output: goplsModulePath + " v0.24.1\n"},
		{name: "older release untested", output: goplsModulePath + " v0.23.0\n"},
		{name: "oversized", output: strings.Repeat("secret=credential", maxVersionOutput)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			release, err := parseVersionOutput(test.output)
			if test.valid {
				c.Assert(err, qt.IsNil)
				c.Assert(release, qt.Equals, fixture.Release)
				return
			}
			assertExecutableCode(t, err, contract.CodeUnsupportedBackend)
			if test.output != "" {
				c.Assert(err.Error(), qt.Not(qt.Contains), test.output, qt.Commentf("untrusted output must not appear in public failures"))
			}
		})
	}
}

func TestBuildQualification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*debug.BuildInfo)
	}{
		{name: "wrong main package", change: func(info *debug.BuildInfo) { info.Path = "example.org/fork/cmd/gopls" }},
		{name: "wrong module", change: func(info *debug.BuildInfo) { info.Main.Path = "example.org/fork" }},
		{name: "unknown release", change: func(info *debug.BuildInfo) { info.Main.Version = "v0.24.1" }},
		{name: "missing checksum", change: func(info *debug.BuildInfo) { info.Main.Sum = "" }},
		{name: "unqualified checksum", change: func(info *debug.BuildInfo) { info.Main.Sum = "h1:other" }},
		{name: "replaced main", change: func(info *debug.BuildInfo) { info.Main.Replace = &debug.Module{Path: "example.org/fork"} }},
		{name: "replaced dependency", change: func(info *debug.BuildInfo) {
			info.Deps = []*debug.Module{{Path: "golang.org/x/tools", Replace: &debug.Module{Path: "example.org/tools"}}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := loadReleaseFixture(t, "v0.24.0")
			test.change(&fixture.BuildInfo)
			_, err := qualifyBuild(&fixture.BuildInfo)
			assertExecutableCode(t, err, contract.CodeUnsupportedBackend)
		})
	}
}

func TestInspectExecutableRefusesUnqualifiedFiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path func(*testing.T) string
		code contract.Code
	}{
		{name: "relative path", path: func(*testing.T) string { return "gopls" }, code: contract.CodeInvalidConfiguration},
		{name: "missing file", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "secret-token") }, code: contract.CodeBackendFailure},
		{name: "directory", path: func(t *testing.T) string { return t.TempDir() }, code: contract.CodeUnsupportedBackend},
		{name: "script with plausible output", path: func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "unqualified")
			c := qt.New(t)
			// #nosec G306 -- Owned test script is executable so an erroneous version-probe fallback would be observable.
			c.Assert(os.WriteFile(path, []byte("#!/bin/sh\nprintf 'golang.org/x/tools/gopls v0.24.0\\n'\n"), 0o700), qt.IsNil)
			return path
		}, code: contract.CodeUnsupportedBackend},
		{name: "unqualified Go binary", path: func(t *testing.T) string {
			c := qt.New(t)
			path, err := os.Executable()
			c.Assert(err, qt.IsNil)
			return path
		}, code: contract.CodeUnsupportedBackend},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			path := test.path(t)
			executable, err := InspectExecutable(context.Background(), path, nil)
			c.Assert(executable, qt.IsNil)
			assertExecutableCode(t, err, test.code)
			c.Assert(err.Error(), qt.Not(qt.Contains), path)
			data, marshalErr := json.Marshal(err)
			c.Assert(marshalErr, qt.IsNil)
			c.Assert(string(data), qt.Not(qt.Contains), path)
		})
	}
}

func TestExecutableInspectionCancellation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		code contract.Code
		want error
	}{
		{name: "cancelled", ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, code: contract.CodeCancelled, want: context.Canceled},
		{name: "expired", ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Time{})
		}, code: contract.CodeTimeout, want: context.DeadlineExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			ctx, cancel := test.ctx()
			defer cancel()
			_, err := InspectExecutable(ctx, filepath.Join(t.TempDir(), "not-executed"), nil)
			assertExecutableCode(t, err, test.code)
			c.Assert(err, qt.ErrorIs, test.want)
		})
	}
}

func TestInspectStockExecutable(t *testing.T) {
	path := os.Getenv("GOPLSD_TEST_GOPLS")
	if path == "" {
		t.Skip("opt in with GOPLSD_TEST_GOPLS and GOPLSD_TEST_GOPLS_VERSION")
	}
	c := qt.New(t)
	version := os.Getenv("GOPLSD_TEST_GOPLS_VERSION")
	c.Assert(version, qt.Not(qt.Equals), "")
	root := t.TempDir()
	environment := append(os.Environ(), "GOENV=off", "GOTOOLCHAIN=local", "GOTELEMETRY=off", "GOPACKAGESDRIVER=off", "GOPROXY=off", "GOSUMDB=off",
		"GOPATH="+filepath.Join(root, "go-path"), "GOCACHE="+filepath.Join(root, "go-cache"), "GOMODCACHE="+filepath.Join(root, "go-modules"),
		"GOPLSCACHE="+filepath.Join(root, "gopls-cache"), "XDG_CONFIG_HOME="+filepath.Join(root, "config"), "XDG_CACHE_HOME="+filepath.Join(root, "cache"))
	executable, err := InspectExecutable(context.Background(), path, environment)
	c.Assert(err, qt.IsNil)
	c.Assert(executable.Release().Version, qt.Equals, version)
	c.Assert(executable.SHA256(), qt.HasLen, 64)
	c.Assert(filepath.IsAbs(executable.Path()), qt.IsTrue)
	c.Assert(executable.Verify(context.Background(), path), qt.IsNil)
	t.Logf("qualified %s, source %s, executable sha256 %s", version, executable.Release().SourceRevision, executable.SHA256())
}

func TestExecutableVerifyDetectsReplacementAndMutation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(*testing.T, string)
		valid  bool
	}{
		{name: "unchanged", change: func(*testing.T, string) {}, valid: true},
		{name: "same pathname and bytes but new file", change: func(t *testing.T, path string) {
			c := qt.New(t)
			// #nosec G304 -- path is the owned temporary identity fixture created by this test.
			data, err := os.ReadFile(path)
			c.Assert(err, qt.IsNil)
			c.Assert(os.Rename(path, path+".previous"), qt.IsNil)
			// #nosec G703 -- The test replaces only its own temporary fixture at the same explicitly supplied path.
			c.Assert(os.WriteFile(path, data, 0o600), qt.IsNil)
		}},
		{name: "same file same size changed bytes", change: func(t *testing.T, path string) {
			c := qt.New(t)
			before, err := os.Stat(path)
			c.Assert(err, qt.IsNil)
			c.Assert(os.WriteFile(path, []byte("different bytes!"), 0o600), qt.IsNil)
			c.Assert(os.Chtimes(path, before.ModTime(), before.ModTime()), qt.IsNil)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			path := filepath.Join(t.TempDir(), "backend")
			c.Assert(os.WriteFile(path, []byte("original bytes!!"), 0o600), qt.IsNil)
			snapshot, _, err := readExecutable(context.Background(), path, false)
			c.Assert(err, qt.IsNil)
			executable := &Executable{path: path, file: snapshot.file, digest: snapshot.digest}
			test.change(t, path)
			err = executable.Verify(context.Background(), path)
			if test.valid {
				c.Assert(err, qt.IsNil)
				return
			}
			assertExecutableCode(t, err, contract.CodeUnsupportedBackend)
			c.Assert(err, qt.ErrorIs, errExecutableChanged)
		})
	}
}

func TestExecutableVerifyAcceptsSameFileAlias(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := t.TempDir()
	path, alias := filepath.Join(dir, "backend"), filepath.Join(dir, "alias")
	c.Assert(os.WriteFile(path, []byte("identity bytes"), 0o600), qt.IsNil)
	c.Assert(os.Link(path, alias), qt.IsNil)
	snapshot, _, err := readExecutable(context.Background(), path, false)
	c.Assert(err, qt.IsNil)
	executable := &Executable{path: path, file: snapshot.file, digest: snapshot.digest}
	c.Assert(executable.Verify(context.Background(), alias), qt.IsNil)
	c.Assert(os.Rename(path, path+".previous"), qt.IsNil)
	c.Assert(os.WriteFile(path, []byte("identity bytes"), 0o600), qt.IsNil)
	// The alias still names the original file, but the selected launch path no
	// longer does. Comparing only the handshake path would accept the wrong run.
	assertExecutableCode(t, executable.Verify(context.Background(), alias), contract.CodeUnsupportedBackend)
}

func TestProbeVersionBoundsChildOutputAndLifetime(t *testing.T) {
	helper := buildVersionHelper(t)
	tests := []struct {
		name string
		code contract.Code
		want error
	}{
		{name: "good"},
		{name: "flood", code: contract.CodeResourceExhausted, want: errVersionOutputLimit},
		{name: "failure", code: contract.CodeBackendFailure},
		{name: "wait", code: contract.CodeTimeout, want: context.DeadlineExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			name := test.name
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			path := filepath.Join(t.TempDir(), name)
			c.Assert(os.Link(helper, path), qt.IsNil)
			// Only the waiting child exercises an early caller deadline.
			// Starting the helper on a busy Windows runner can itself take
			// over a second. All other cases use the normal probe limit.
			ctx := t.Context()
			if test.code == contract.CodeTimeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			output, err := probeVersion(ctx, path, nil)
			if test.code == "" {
				c.Assert(err, qt.IsNil)
				c.Assert(output, qt.Equals, "golang.org/x/tools/gopls v0.24.0\n")
				return
			}
			assertExecutableCode(t, err, test.code)
			c.Assert(output, qt.Equals, "")
			if test.want != nil {
				c.Assert(err, qt.ErrorIs, test.want)
			}
			c.Assert(err.Error(), qt.Not(qt.Contains), "private-token")
		})
	}
}

// A version child that is slow to be scheduled is not hung. The probe keeps
// waiting past the bound of an identity read, so a fully loaded host does not
// fail installation or startup (#183).
func TestProbeVersionOutlastsAnIdentityRead(t *testing.T) {
	t.Parallel()
	helper := buildVersionHelper(t)
	c := qt.New(t)
	c.Assert(versionProbeTimeout > executableTimeout+5*time.Second, qt.IsTrue)
	name := "slow"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	c.Assert(os.Link(helper, path), qt.IsNil)
	started := time.Now()
	output, err := probeVersion(context.Background(), path, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(output, qt.Equals, "golang.org/x/tools/gopls v0.24.0\n")
	c.Assert(time.Since(started) > executableTimeout, qt.IsTrue)
}

func TestProbeVersionUsesSelectedEnvironment(t *testing.T) {
	helper := buildVersionHelper(t)
	c := qt.New(t)
	name := "environment"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	c.Assert(os.Link(helper, path), qt.IsNil)
	t.Setenv("GOPLSD_VERSION_HELPER_VALUE", "ambient")
	tests := []struct {
		name        string
		environment []string
		want        string
	}{
		{name: "nil inherits ambient", want: "ambient"},
		{name: "explicit environment", environment: []string{"GOPLSD_VERSION_HELPER_VALUE=owned"}, want: "owned"},
		{name: "empty environment excludes ambient", environment: []string{}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			output, err := probeVersion(context.Background(), path, test.environment)
			c.Assert(err, qt.IsNil)
			c.Assert(output, qt.Equals, test.want)
		})
	}
}

func buildVersionHelper(t *testing.T) string {
	t.Helper()
	c := qt.New(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	program := `package main
import ("fmt"; "os"; "path/filepath"; "strings"; "time")
func main() {
 switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
 case "flood": fmt.Print(strings.Repeat("private-token", 10000))
 case "failure": fmt.Fprint(os.Stderr, "private-token"); os.Exit(2)
 case "wait": for { time.Sleep(time.Hour) }
 case "slow": time.Sleep(6 * time.Second); fmt.Println("golang.org/x/tools/gopls v0.24.0")
 case "environment": fmt.Print(os.Getenv("GOPLSD_VERSION_HELPER_VALUE"))
 default: fmt.Println("golang.org/x/tools/gopls v0.24.0")
 }
}
`
	c.Assert(os.WriteFile(source, []byte(program), 0o600), qt.IsNil)
	executable := filepath.Join(dir, "helper")
	compilerName := os.Getenv("GO")
	if compilerName == "" {
		compilerName = "go"
	}
	compiler, err := exec.LookPath(compilerName)
	c.Assert(err, qt.IsNil)
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// #nosec G204 G702 -- Uses the selected Go toolchain to build only the owned fixed helper source, without a shell or network modules.
	cmd := exec.CommandContext(ctx, compiler, "build", "-o", executable, source)
	cmd.Env = append(os.Environ(), "GOENV=off", "GOFLAGS=", "GOWORK=off", "GO111MODULE=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("build owned version helper: %s", output))
	return executable
}

func assertExecutableCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	c := qt.New(t)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure, qt.Commentf("expected %s, got %v", code, err))
	c.Assert(failure.Data().Code, qt.Equals, code)
}
