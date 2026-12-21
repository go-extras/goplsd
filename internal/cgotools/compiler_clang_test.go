package cgotools

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestClangAssemblyProbe(t *testing.T) {
	const message = `report("Failed to init asm args");`
	const label = `extern int open(void) __asm("_" "open" "$UNIX2003");`
	const barrier = `__asm__ __volatile__("" : : "r"(p) : "memory");`
	for _, row := range []struct {
		input  string
		object bool
	}{
		{"extern int open(void);", false},
		{message, false},
		{barrier + message + label, false},
		{`report(1, "asm code and asm data");`, false},
		{`const char *text = "asm";`, false},
		{message + `__asm__(".incbin \"input.bin\"");`, true},
		{`asm(".include \"x.s\"");` + message, true},
		{`report("print", asm volatile ("nop"));`, true},
		{`report("text \"with asm words");`, true},
		{`report("asm args\n");`, true},
		{`report("asm args" "more");`, true},
		{`report("asm args`, true},
		{`report("asm ` + strings.Repeat("X", maxAsmSuffix) + `");`, true},
		{`report("asm words");` + strings.Repeat(" ", maxAsmSuffix) + "asm", true},
		{label + barrier, false},
		{`__asm__ volatile("" ::: "memory");`, false},
		{`asm__("" : "+r"(i));`, false},
		{label + strings.Repeat(" ", 300) + barrier, false},
		{label + `__asm__(".incbin \"input.bin\"");`, true},
		{`__asm__("" ".include \"x.s\"");` + barrier, true},
		{`asm("prefix" ".include");`, true},
		{`asm("\x2eincbin");`, true},
		{`asm("label.name");`, true},
		{`asm volatile("nop");`, true},
		{`asm volatile("" : "+r"(asm(".include")));`, true},
		{`asm("unterminated`, true},
		{"asm", true},
		{"asm(" + strings.Repeat(" ", maxAsmSuffix) + `"name")`, true},
		{"asm(\n\"name\")", true},
		{label + barrier + `asm(".macro foo");`, true},
	} {
		for split := 0; split <= len(row.input); split++ {
			var probe clangAssemblyProbe
			for _, chunk := range []string{row.input[:split], row.input[split:]} {
				if n, err := probe.Write([]byte(chunk)); err != nil || n != len(chunk) {
					t.Fatalf("write returned %d and %v", n, err)
				}
				if probe.possible && probe.pending != nil {
					t.Fatal("kept preprocessor output after choosing object comparison")
				}
				if len(probe.pending) > maxAsmSuffix+3 {
					t.Fatalf("retained %d bytes between writes", len(probe.pending))
				}
			}
			if got := probe.needsObject(); got != row.object {
				t.Fatalf("split at %d in %q, got %t, want %t", split, row.input, got, row.object)
			}
		}
	}
}

func TestClangMessageAcrossWrites(t *testing.T) {
	for _, row := range []struct {
		end    string
		object bool
	}{
		{"", false},
		{`asm volatile(".incbin \"bytes\"");`, true},
	} {
		var probe clangAssemblyProbe
		text := strings.Repeat(`report("plain asm message");`, 32) + row.end
		for i := range len(text) {
			if n, err := probe.Write([]byte{text[i]}); n != 1 || err != nil {
				t.Fatalf("write returned %d and %v", n, err)
			}
			if len(probe.pending) > maxAsmSuffix+3 {
				t.Fatal("lookahead exceeded the existing bound")
			}
		}
		if got := probe.needsObject(); got != row.object {
			t.Fatalf("end %q: object %t", row.end, got)
		}
	}
}

func TestClangCRequiresOneFrontend(t *testing.T) {
	call := compilerCall{DriverPlan: true, DriverTools: []compilerFile{{Physical: "/usr/bin/clang"}}}
	for _, row := range []struct {
		argv     string
		eligible bool
	}{
		{"-c f.c", true},
		{"-xc -", true},
		{"-c f.S", false},
		{"-c f.cpp", false},
		{"-xc++ f.c", false},
		{"-Xassembler f.c", false},
		{"-Wa,-I/usr/include f.c", false},
		{"-Xclang f.c", false},
		{"-fplugin=test f.c", false},
		{"-fpass-plugin=test.dylib f.c", false},
		{"--config=compiler.cfg f.c", false},
		{"-mllvm -load test.dylib f.c", false},
		{"@file f.c", false},
	} {
		call.Args = strings.Fields(row.argv)
		if got := call.clangC([]string{"/usr/bin/clang"}); got != row.eligible {
			t.Fatalf("%s, got %t", row.argv, got)
		}
	}
	call.Args = []string{"f.c"}
	for _, tools := range [][]compilerFile{nil, {{Physical: "/usr/bin/cc1"}}, {{Physical: "/usr/bin/clang"}, {Physical: "/usr/bin/as"}}} {
		call.DriverTools = tools
		if call.clangC([]string{"/usr/bin/clang"}) {
			t.Fatal("unexpectedly eligible driver")
		}
	}
}

func TestClangConfiguredOptions(t *testing.T) {
	call := compilerCall{
		DriverPlan: true, DriverTools: []compilerFile{{Physical: "/usr/bin/clang"}},
		Args: []string{"-c", "file.c"},
	}
	for _, row := range []struct {
		command  string
		eligible bool
	}{
		{"clang -isysroot /SDK -O2", true},
		{"clang -Xclang -load -Xclang pass.dylib", false},
		{"clang -fpass-plugin=pass.dylib", false},
		{"clang -fplugin=pass.dylib", false},
		{"clang -Xassembler -I", false},
		{"clang -Wa,-I.", false},
		{"clang -xc++", false},
		{"clang @driver.rsp", false},
		{"clang --config=local.cfg", false},
		{"", false},
	} {
		if got := call.clangC(strings.Fields(row.command)); got != row.eligible {
			t.Errorf("CC %q, got %t, want %t", row.command, got, row.eligible)
		}
	}
}

func TestClangHeaderBarrierStillTracksSelection(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Apple Clang")
	}
	clang, err := exec.LookPath("/usr/bin/clang")
	if err != nil {
		t.Skip("Apple Clang unavailable")
	}
	root := t.TempDir()
	t.Chdir(root)
	journal := filepath.Join(root, "journal")
	work := compilerWorkDir(journal)
	output := filepath.Join(work, "go-build1", "b001", "output.o")
	for _, path := range []string{journal, filepath.Dir(output), compilerPreambleDir(work)} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	source := `extern int helper(void) __asm("_" "helper" "$UNIX2003");
#if __has_include("new.h")
#define ANSWER 10
#else
#define ANSWER 11
#endif
extern void report(const char *);
int f(void) { report("Failed to init asm args"); __asm__ __volatile__("" ::: "memory"); return ANSWER; }
`
	if err := os.WriteFile("test.c", []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	compiler := []string{clang}
	encoded, err := json.Marshal(compilerConfig{Command: compiler, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(encoded))
	var stderr bytes.Buffer
	args := []string{compilerAdapter, "CC", "-g", "-o", output, "-c", "test.c"}
	if code, ok := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &stderr); code != 0 || !ok {
		t.Fatalf("compiler status %d, selected %t: %s", code, ok, stderr.String())
	}
	records, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("journal records %q, err=%v", records, err)
	}
	data, err := os.ReadFile(records[0])
	if err != nil {
		t.Fatal(err)
	}
	var saved compilerCall
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Assembly != nil || saved.Preprocessed == nil || !saved.Confirmed {
		t.Fatalf("expected preprocessing without object replay, driver plan %t, tools %d", saved.DriverPlan, len(saved.DriverTools))
	}
	if ok, err := CompilerCurrent(t.Context(), journal, compiler); !ok || err != nil {
		t.Fatalf("unchanged replay %t, %v", ok, err)
	}
	if err := os.WriteFile("new.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := CompilerCurrent(t.Context(), journal, compiler); ok || err != nil {
		t.Fatalf("changed lookup %t, %v", ok, err)
	}
}

func TestClangGeneratedInputReplay(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Apple Clang")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	journal := filepath.Join(root, "compiler")
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build19")
	pkg := filepath.Join(build, "b007")
	for _, dir := range []string{journal, pkg, "earlier"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const header = "#define ANSWER 42\n"
	if err := os.WriteFile(filepath.Join(pkg, "_cgo_export.h"), []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
	source := "#include <_cgo_export.h>\nint f(void) { return ANSWER; }\n"
	if err := os.WriteFile("test.c", []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	compiler := []string{"/usr/bin/clang"}
	encoded, err := json.Marshal(compilerConfig{Command: compiler, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(encoded))
	args := []string{compilerAdapter, "CC", "-I", "earlier", "-I", pkg, "-o", filepath.Join(pkg, "a.o"), "-c", "test.c"}
	var stderr bytes.Buffer
	if code, ok := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &stderr); code != 0 || !ok {
		t.Fatalf("compiler status %d, selected %t: %s", code, ok, stderr.String())
	}
	if err := os.RemoveAll(build); err != nil {
		t.Fatal(err)
	}
	records, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("got %d records, err=%v", len(records), err)
	}
	data, err := os.ReadFile(records[0])
	if err != nil {
		t.Fatal(err)
	}
	var saved compilerCall
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.pairedClangReplay(compiler) {
		t.Fatal("expected paired replay of the generated input")
	}
	check := func(want bool) {
		t.Helper()
		ok, err := CompilerCurrent(t.Context(), journal, compiler)
		if ok != want || err != nil {
			t.Fatalf("replay = %t, %v, want %t", ok, err, want)
		}
		if _, err := os.Stat(build); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary build survived the replay: %v", err)
		}
	}
	check(true)
	// Identical contents still change the selected set of dependencies.
	if err := os.WriteFile(filepath.Join("earlier", "_cgo_export.h"), []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(filepath.Join("earlier", "_cgo_export.h")); err != nil {
		t.Fatal(err)
	}
	// The driver plan is checked independently of preprocessing.
	saved.DriverTools[0].Path += ".missing"
	if ok, err := saved.dependenciesCurrent(t.Context(), compiler, work); ok || err != nil {
		t.Fatalf("accepted a different driver tool: %t, %v", ok, err)
	}
	check(true)
}
