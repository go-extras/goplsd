package cgotools

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestFortranRejectsACompilerWithoutSupportedProof(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires the Unix compiler adapter")
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "compiler-FC")
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build12", "b001")
	if err := os.MkdirAll(build, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "compiled")
	command := []string{"/bin/sh", "-c", `
		if [ "$1" = --version ]; then
			printf '%s\n' 'Other Fortran'
			exit 0
		fi
		touch "$MARKER"
		exit 1
	`, "fortran"}
	call := compilerCall{Dir: dir, Args: []string{"-o", filepath.Join(build, "_x001.o"), "-c", "a.f90"},
		Environment: append(os.Environ(), "MARKER="+marker)}
	config := compilerConfig{Directory: journal, Command: command, WorkDir: work}
	if status := call.runObservedFortran(t.Context(), config, 1, io.Discard); status != 1 {
		t.Fatalf("compiler status = %d, want failure without a supported proof", status)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverifiable compilation ran: %v", err)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
		t.Fatalf("CompilerCurrent = %v, %v, want invalidated observation", current, err)
	}
}

// A module-only interface change need not affect the object. Its replay
// must invalidate the observation while leaving the original output in place.
func TestCompilerFortranReplaysModules(t *testing.T) {
	compiler, err := exec.LookPath("gfortran")
	if err != nil {
		t.Skip("no GNU Fortran compiler")
	}
	command := []string{compiler}
	if !isGNUFortran(t.Context(), command, t.TempDir(), os.Environ()) {
		t.Skip("requires qualified GNU Fortran")
	}
	for _, source := range []struct{ file, include string }{
		{"shape.f90", "      include 'width.fi'"},
		{"shape.F", `#include "width.fi"`},
	} {
		t.Run(source.file, func(t *testing.T) {
			testFortranModuleReplay(t, command, source.file, source.include)
		})
	}
}

func testFortranModuleReplay(t *testing.T, command []string, name, directive string) {
	t.Helper()
	root := t.TempDir()
	journal := filepath.Join(root, "journal")
	work := compilerWorkDir(journal)
	object := filepath.Join(work, "go-build1", "b001", "output.o")
	moduleDir := filepath.Join(root, "module output")
	includes := filepath.Join(root, "includes")
	for _, dir := range []string{journal, filepath.Dir(object), includes, moduleDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, name), "      module shape\n"+directive+"\n      end module shape\n")
	// The -I directory wins even when -J appears first on the command line.
	write(filepath.Join(moduleDir, "width.fi"), "      integer, parameter :: width = 4\n")
	include := filepath.Join(includes, "width.fi")
	write(include, "      integer, parameter :: width = 7\n")
	call := compilerCall{Dir: root, Environment: os.Environ(), Args: []string{
		"-frecord-gcc-switches", "-J", moduleDir, "-I", includes, "-I" + filepath.Dir(object), "-o", object, "-c", name,
	}}
	output := fortranOutput(call.Args, work)
	if status := call.runObservedFortran(t.Context(), compilerConfig{Directory: journal, Command: command, WorkDir: work}, output, io.Discard); status != 0 || !call.Confirmed {
		t.Fatalf("compile: status = %d, confirmed = %t", status, call.Confirmed)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("untouched module: current = %t, err = %v", current, err)
	}
	goWork := filepath.Join(work, "go-build1")
	if err := os.RemoveAll(goWork); err != nil {
		t.Fatal(err)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("cleaned Go work directory: current = %t, err = %v", current, err)
	}
	if _, err := os.Stat(goWork); !os.IsNotExist(err) {
		t.Fatalf("replay left its work directory: err = %v", err)
	}
	if len(call.Fortran.Modules) != 1 || call.Fortran.Modules[0].Name != "shape.mod" {
		t.Fatalf("missing produced module: %v", call.Fortran.Modules)
	}
	module := filepath.Join(moduleDir, "shape.mod")
	before, _, err := watch.ProveFileDigest(t.Context(), module, maxCompilerInput)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := os.Stat(include)
	if err != nil {
		t.Fatal(err)
	}
	write(include, "      integer, parameter :: width = 9\n")
	if err := os.Chtimes(include, stamp.ModTime(), stamp.ModTime()); err != nil {
		t.Fatal(err)
	}
	replay, _, err := call.replayFortran(t.Context(), command, work, output)
	if err != nil || replay.Object != call.Fortran.Object {
		t.Fatalf("fixture must change only the module: original = %v, replay = %v, err = %v", call.Fortran.Object, replay.Object, err)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
		t.Fatalf("changed module: current = %t, err = %v", current, err)
	}
	after, _, err := watch.ProveFileDigest(t.Context(), module, maxCompilerInput)
	if err != nil || before != after {
		t.Fatalf("replay changed the original module: err = %v", err)
	}
}
