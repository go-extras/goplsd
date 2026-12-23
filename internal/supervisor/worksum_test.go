package supervisor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/testmodule"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestWorkspaceChecksumGuard(t *testing.T) {
	goExecutable := fixtureGoExecutable(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(root, "a")
	const dependency = "example.test/checksumdependency"
	if err := os.Mkdir(module, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"go.work":   "go 1.26.11\nuse ./a\n",
		"a/go.mod":  "module example.test/readguard\n\ngo 1.26.11\nrequire " + dependency + " " + testmodule.Version + "\n",
		"a/main.go": "package readguard\nimport _ \"" + dependency + "\"\n",
	} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	work := filepath.Join(root, "go.work")
	sum := work + ".sum"
	environment := append([]string(nil), os.Environ()...)
	for key, value := range map[string]string{"GOWORK": work, "GOTOOLCHAIN": "local", "GOENV": "off", "GOFLAGS": "-mod=readonly", "GOPROXY": "off", "GOSUMDB": "off", "GONOPROXY": "none", "GOVCS": "*:off", "GOMODCACHE": t.TempDir(), "GOCACHE": t.TempDir()} {
		environment = setEnv(environment, key, value)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	proxy := testmodule.Proxy(t, dependency, map[string]string{"input.go": "package checksumdependency\n"})
	downloadEnv := append([]string(nil), environment...)
	for key, value := range map[string]string{"GOWORK": "off", "GOFLAGS": "", "GOPROXY": watch.PathURI(proxy)} {
		downloadEnv = setEnv(downloadEnv, key, value)
	}
	// #nosec G204 G702 -- This command populates the test's module cache from its own file proxy.
	download := exec.CommandContext(ctx, goExecutable, "mod", "download", "-modcacherw", dependency+"@"+testmodule.Version)
	download.Dir, download.Env = root, downloadEnv
	if output, err := download.CombinedOutput(); err != nil {
		t.Fatalf("seed checksum fixture: %v %s", err, output)
	}
	// The unguarded control is confined to this synthetic checkout. It proves
	// the dangerous workspace exception still exists in the selected compiler.
	// #nosec G204 G702 -- The test invokes the selected Go tool directly without a shell.
	command := exec.CommandContext(ctx, goExecutable, "list", "-deps", "./...")
	command.Dir, command.Env = module, environment
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("offline control fixture: %v %s", err, output)
	}
	// #nosec G304 -- Reads only the checksum created in the owned control fixture.
	expected, err := os.ReadFile(sum)
	if err != nil || len(expected) == 0 {
		t.Fatal("control did not exercise checksum mutation", err)
	}
	if err := os.Remove(sum); err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(root, "private")
	if err := localipc.Prepare(runtimeDir); err != nil {
		t.Fatal(err)
	}
	for _, exists := range []bool{false, true} {
		if exists {
			// #nosec G703 -- The checksum path is inside the test-owned temporary checkout.
			if err := os.WriteFile(sum, expected, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		overlay, cleanup, err := workspaceChecksumOverlay(ctx, runtimeDir, environment)
		if err != nil {
			t.Fatal(err)
		}
		collected := newGapCollector([]string{module}, environment)
		_, loadErr := listPackages(ctx, goExecutable, module, environment, nil, overlay, "./...", collected)
		count := collected.gaps.report.Packages
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
		diagnoseErr := DiagnoseWorkspace(ctx, runtimeDir, SessionSpec{Root: module, ModuleRoots: []string{module}, GoExecutable: goExecutable, Environment: environment})
		// #nosec G304 -- Verifies the owned fixture's exact checksum bytes after validation.
		actual, readErr := os.ReadFile(sum)
		if !exists {
			if loadErr == nil || !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("guard allowed mutation: load=%v read=%v", loadErr, readErr)
			}
			if code := gocommandguard.PackageLoadCode(loadErr); code != contract.CodeWorkspaceChecksumMissing {
				t.Fatalf("missing workspace checksum code = %s, want %s: %v", code, contract.CodeWorkspaceChecksumMissing, loadErr)
			}
			typed, ok := errors.AsType[*contract.Error](diagnoseErr)
			if !ok || typed.Data().Code != contract.CodeWorkspaceChecksumMissing || strings.Contains(typed.Error(), root) || strings.Contains(typed.Error(), dependency) {
				t.Fatalf("unsafe or unstructured workspace diagnosis: %T %v", diagnoseErr, diagnoseErr)
			}
		} else if loadErr != nil || diagnoseErr != nil || count != 1 || readErr != nil || !bytes.Equal(expected, actual) {
			t.Fatalf("existing checksum semantics changed: count=%d load=%v diagnose=%v read=%v", count, loadErr, diagnoseErr, readErr)
		}
	}
}

func fixtureGoExecutable(t *testing.T) string {
	t.Helper()
	selected := os.Getenv("GO")
	if selected == "" {
		selected = "go"
	}
	path, err := exec.LookPath(selected)
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
