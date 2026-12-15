package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCompilerRechecksAnEarlierAssembler(t *testing.T) {
	if !observesAssembly() {
		t.Skip("requires a qualified local assembler")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	assembler, err := exec.LookPath("as")
	if err != nil {
		t.Skip("no assembler")
	}
	root := t.TempDir()
	t.Chdir(root)
	first := filepath.Join(root, "first tools")
	second := filepath.Join(root, "second tools")
	journal := filepath.Join(root, "journal")
	work := compilerWorkDir(journal)
	object := filepath.Join(work, "go-build1", "b001", "output.o")
	for _, dir := range []string{first, second, journal, filepath.Dir(object)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(assembler, filepath.Join(second, "as")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("shape.c", []byte("int f(void) { return 7; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	command := []string{compiler}
	settings, err := json.Marshal(compilerConfig{Directory: journal, Command: command, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(settings))
	args := []string{compilerAdapter, "CC"}
	if runtime.GOOS == "darwin" {
		args = append(args, "-fno-integrated-as")
	}
	args = append(args, "-B", first+"/", "-B", second+"/", "-o", object, "-c", "shape.c")
	var diagnostics bytes.Buffer
	if code, selected := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &diagnostics); !selected || code != 0 {
		t.Fatalf("compile: selected = %t, status = %d, diagnostics = %s", selected, code, diagnostics.String())
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("original assembler: current = %t, err = %v", current, err)
	}

	// Both names point at the same executable. Its earlier selection must
	// still invalidate the proof even if the previous file is unchanged.
	earlier := filepath.Join(first, "as")
	if err := os.Symlink(assembler, earlier); err != nil {
		t.Fatal(err)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
		t.Fatalf("earlier assembler: current = %t, err = %v", current, err)
	}
	if err := os.Remove(earlier); err != nil {
		t.Fatal(err)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("restored assembler: current = %t, err = %v", current, err)
	}
}

// A stable -isysroot argument can select a different SDK directory.
func TestCompilerRechecksAReboundSysroot(t *testing.T) {
	if !observesAssembly() {
		t.Skip("requires Darwin Clang or Linux GCC")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	root := t.TempDir()
	t.Chdir(root)
	sdk := func(digit string) string {
		t.Helper()
		sdkRoot := filepath.Join(root, "sdk-"+digit)
		include := filepath.Join(sdkRoot, "usr", "include")
		if err := os.MkdirAll(include, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(include, "fixture_sdk_extent.h"), []byte("#define SDK_EXTENT "+digit+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return sdkRoot
	}
	initial, replacement := sdk("7"), sdk("9")
	sysroot := filepath.Join(root, "selected")
	if err := os.Symlink(initial, sysroot); err != nil {
		t.Fatal(err)
	}
	source := []byte("#include <fixture_sdk_extent.h>\n_Static_assert(SDK_EXTENT == 7, \"SDK extent changed\");\n")
	if err := os.WriteFile("shape.c", source, 0o600); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(root, "journal")
	work := compilerWorkDir(journal)
	object := filepath.Join(work, "go-build1", "b001", "output.o")
	for _, dir := range []string{journal, filepath.Dir(object)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	flags := []string{"--sysroot=" + sysroot, "-I=/usr/include"}
	if runtime.GOOS == "darwin" {
		flags = []string{"-isysroot", sysroot, "-iwithsysroot", "/usr/include"}
	}
	command := []string{compiler}
	settings, err := json.Marshal(compilerConfig{Directory: journal, Command: command, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(settings))
	args := append([]string{compilerAdapter, "CC"}, flags...)
	args = append(args, "-o", object, "-c", "shape.c")
	var diagnostics bytes.Buffer
	if code, selected := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &diagnostics); !selected || code != 0 {
		t.Fatalf("compile: selected = %t, status = %d, diagnostics = %s", selected, code, diagnostics.String())
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("original SDK: current = %t, err = %v", current, err)
	}

	if err := os.Remove(sysroot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacement, sysroot); err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- The compiler checks the fixed source and SDK fixture.
	control := exec.CommandContext(t.Context(), compiler, append(flags, "-fsyntax-only", "shape.c")...)
	output, err := control.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("SDK extent changed")) {
		t.Fatalf("direct compile with the replacement SDK: err = %v, diagnostics = %s", err, output)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
		t.Fatalf("rebound SDK: current = %t, err = %v", current, err)
	}
}

// Apple Clang 21 for macOS ships as a universal binary larger than the
// input-file limit. Verify its whole contents and the cached observation.
func TestLargeCompilerDriver(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("large universal macOS compiler")
	}
	cache, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cache.Close(); err != nil {
			t.Error(err)
		}
	}()
	path := filepath.Join(t.TempDir(), "clang")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const size = 290664032
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := observeCompilerFile(ctx, path); err == nil {
		t.Fatal("ordinary compiler input exceeded its size limit")
	}
	driver, err := observeDriverFile(ctx, cache, path)
	if err != nil {
		t.Fatal(err)
	}
	if !driver.current(ctx) {
		t.Fatal("fresh driver observation rejected")
	}
	reused, err := observeDriverFile(ctx, cache, path)
	if err != nil || reused != driver {
		t.Fatalf("cached driver differs: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- the sparse file is an owned compiler fixture.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte{1}, size-1)
	if closeErr := f.Close(); closeErr != nil || err != nil {
		t.Fatalf("changing final byte: %v, %v", err, closeErr)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if driver.current(ctx) {
		t.Fatal("a change beyond the ordinary input limit went undetected")
	}
}
