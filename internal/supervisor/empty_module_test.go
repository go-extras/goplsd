package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

// A selected module that holds no Go source, such as a nested docs module,
// is a Go root whose initial validation fails. The contract names
// workspace_load_failed for it, not unavailable_root (#410).
func TestDiagnoseWorkspaceRefusesAModuleWithoutPackages(t *testing.T) {
	goExecutable := fixtureGoExecutable(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(root, "docs")
	if err := os.MkdirAll(filepath.Join(module, "content"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"go.mod": "module example.test/docs\n\ngo 1.26.0\n", "content/index.md": "# Docs\n"} {
		// #nosec G306 -- Test-owned fixture files.
		if err := os.WriteFile(filepath.Join(module, filepath.FromSlash(name)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtimeDir := filepath.Join(root, "private")
	if err := localipc.Prepare(runtimeDir); err != nil {
		t.Fatal(err)
	}
	environment := os.Environ()
	for key, value := range map[string]string{"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOFLAGS": "-mod=readonly", "GOCACHE": t.TempDir(), "GOMODCACHE": t.TempDir()} {
		environment = setEnv(environment, key, value)
	}
	err = DiagnoseWorkspace(t.Context(), runtimeDir, SessionSpec{Root: module, ModuleRoots: []string{module}, GoExecutable: goExecutable, Environment: environment})
	typed, ok := errors.AsType[*contract.Error](err)
	if !ok || typed.Data().Code != contract.CodeWorkspaceLoadFailed {
		t.Fatalf("got %v, want %s", err, contract.CodeWorkspaceLoadFailed)
	}
	if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), "no loaded packages") {
		t.Fatalf("cause %v does not name the missing packages", cause)
	}
}
