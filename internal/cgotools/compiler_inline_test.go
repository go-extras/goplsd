package cgotools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCompilerPreprocessingDetectsChangedErrorWithTheSameOutput(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU C preprocessing")
	}
	compiler, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("no GCC")
	}
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	call := compilerCall{
		Dir: dir, Args: []string{"-E", "-dM", "-xc", "-"},
		Input: []byte(`#if __has_include("marker.h")
#error "found marker"
#else
#error "missing marker"
#endif
`),
	}
	check := func() *preprocessorObservation {
		t.Helper()
		result, err := call.inspectTranslationUnit(t.Context(), []string{compiler}, "-", work)
		if err != nil || result.processed == nil || result.processed.Status == 0 {
			t.Fatalf("expected a preprocessing diagnostic: %+v, %v", result.processed, err)
		}
		return result.processed
	}
	before := check()
	if err := os.WriteFile(filepath.Join(dir, "marker.h"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	after := check()
	if before.Output != after.Output || before.Status != after.Status {
		t.Fatal("fixture changed more than the diagnostic")
	}
	if samePreprocessing(before, after) {
		t.Fatal("different preprocessing diagnostics matched")
	}
}
