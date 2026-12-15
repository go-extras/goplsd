package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

// The package preflight lists packages without compiling them, so cgo never
// runs there. A workspace with cgo files and no C compiler must still fail
// setup instead of reaching gopls, which would answer from a partial
// analysis.
func TestDiagnoseWorkspaceRequiresTheCCompilerOfCgoPackages(t *testing.T) {
	goExecutable := fixtureGoExecutable(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		// #nosec G306 -- Test-owned fixture files.
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("cgo/go.mod", "module example.test/cgo\n\ngo 1.26.0\n")
	write("cgo/wrap.go", "package wrap\n\n// #define N 1\nimport \"C\"\n\nconst N = C.N\n")
	write("cgo/pure.go", "package wrap\n\nconst Pure = true\n")
	write("pure/go.mod", "module example.test/pure\n\ngo 1.26.0\n")
	write("pure/pure.go", "package pure\n\nconst Pure = true\n")
	program := "fixture-cc"
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	compilers := filepath.Join(root, "compilers")
	write("compilers/"+program, "fixture compiler")
	// #nosec G302 -- Go's path lookup requires an executable.
	if err := os.Chmod(filepath.Join(compilers, program), 0o700); err != nil {
		t.Fatal(err)
	}
	runtimeDir := filepath.Join(root, "private")
	if err := localipc.Prepare(runtimeDir); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "absent", "cc")
	environment := os.Environ()
	for key, value := range map[string]string{"GOENV": "off", "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOSUMDB": "off", "GOFLAGS": "-mod=readonly", "GOCACHE": t.TempDir(), "GOMODCACHE": t.TempDir(), "PATH": compilers} {
		environment = setEnv(environment, key, value)
	}
	diagnose := func(module string, settings ...string) error {
		t.Helper()
		env := environment
		for _, setting := range settings {
			key, value, _ := strings.Cut(setting, "=")
			env = setEnv(env, key, value)
		}
		dir := filepath.Join(root, module)
		return DiagnoseWorkspace(t.Context(), runtimeDir, SessionSpec{Root: dir, ModuleRoots: []string{dir}, GoExecutable: goExecutable, Environment: env})
	}

	for _, cc := range []string{missing, "absent-cc"} {
		err := diagnose("cgo", "CGO_ENABLED=1", "CC="+cc)
		typed, ok := errors.AsType[*contract.Error](err)
		if !ok || typed.Data().Code != contract.CodeWorkspaceLoadFailed {
			t.Fatalf("CC=%s: got %v, want %s", cc, err, contract.CodeWorkspaceLoadFailed)
		}
		if want := fmt.Sprintf("C compiler %q not found", cc); !strings.Contains(errors.Unwrap(err).Error(), want) {
			t.Fatalf("CC=%s: cause %q lacks %q", cc, errors.Unwrap(err), want)
		}
		if strings.Contains(typed.Error(), root) {
			t.Fatalf("private path crossed the public boundary: %s", typed.Error())
		}
		probe, ok := errors.AsType[*missingCompilerError](err)
		if !ok || probe.StartupInputsChanged() {
			t.Fatalf("CC=%s: missing compiler should still be absent", cc)
		}
		path := cc
		if !filepath.IsAbs(path) {
			path = filepath.Join(compilers, cc)
		}
		path += filepath.Ext(program)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		// #nosec G306 -- Go's path lookup requires an executable.
		if err := os.WriteFile(path, []byte("fixture compiler"), 0o700); err != nil {
			t.Fatal(err)
		}
		if !probe.StartupInputsChanged() {
			t.Fatalf("CC=%s: missed compiler installation", cc)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for name, check := range map[string]error{
		"compiler by absolute path": diagnose("cgo", "CGO_ENABLED=1", "CC="+filepath.Join(compilers, program)),
		"compiler on PATH":          diagnose("cgo", "CGO_ENABLED=1", "CC="+program),
		"cgo off":                   diagnose("cgo", "CGO_ENABLED=0", "CC="+missing),
		"no cgo files":              diagnose("pure", "CGO_ENABLED=1", "CC="+missing),
	} {
		if check != nil {
			t.Errorf("%s: %v", name, check)
		}
	}
}
