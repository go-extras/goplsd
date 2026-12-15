package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
)

// A valid .incbin replacement can change the object without changing the
// compiler source, preprocessor dependency list, or exit status.
func TestCompilerAssemblyReplaysBinaryIncludes(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires a qualified local assembler")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	for _, suffix := range []string{".s", ".S", ".c", ".cpp"} {
		t.Run(suffix, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			name := "shape" + suffix
			include := filepath.Join(t.TempDir(), "payload.bin")
			if err := os.WriteFile(include, []byte{7}, 0o600); err != nil {
				t.Fatal(err)
			}
			source := ".data\n.incbin " + strconv.Quote(include) + "\n"
			if suffix == ".c" || suffix == ".cpp" {
				source = "int f(void) { return 7; }\n__asm__(" + strconv.Quote(source+".text\n") + ");\n"
			}
			if err := os.WriteFile(name, []byte(source), 0o600); err != nil {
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
			command := []string{compiler}
			settings, err := json.Marshal(compilerConfig{Directory: journal, Command: command, WorkDir: work})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(compilerKey+"_CC", string(settings))
			var diagnostics bytes.Buffer
			args := []string{compilerAdapter, "CC", "-g", "-o", object, "-c", name}
			if code, selected := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &diagnostics); !selected || code != 0 {
				t.Fatalf("compile: selected = %t, status = %d, diagnostics = %s", selected, code, diagnostics.String())
			}
			if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
				logAssemblyReplay(t, journal, work, object, command)
				t.Fatalf("untouched assembly: current = %t, err = %v", current, err)
			}
			stamp, err := os.Stat(include)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(include, []byte{9}, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(include, stamp.ModTime(), stamp.ModTime()); err != nil {
				t.Fatal(err)
			}
			if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
				t.Fatalf("changed binary include: current = %t, err = %v", current, err)
			}
		})
	}
}

func logAssemblyReplay(t *testing.T, journal, work, originalOutput string, compiler []string) {
	t.Helper()
	// #nosec G204 -- The test resolves the fixture compiler using exec.LookPath.
	version, versionErr := exec.CommandContext(t.Context(), compiler[0], "--version").CombinedOutput()
	t.Logf("compiler version: %s (%v)", version, versionErr)
	names, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(names) != 1 {
		t.Logf("compiler journal contains %d observations: %v", len(names), err)
		return
	}
	data, err := os.ReadFile(names[0])
	if err != nil {
		t.Logf("read compiler observation: %v", err)
		return
	}
	var call compilerCall
	if err := json.Unmarshal(data, &call); err != nil || call.Assembly == nil {
		t.Logf("decode compiler observation: %v", err)
		return
	}
	t.Logf("compiler journal confirmed=%t, driver=%v, driver tools current=%t",
		call.Confirmed, call.verifyDriverPlan(t.Context(), compiler, call.source()), call.driverToolsCurrent(t.Context()))
	output := assemblyOutput(call.Args, work)
	if output < 0 {
		output = call.inlineOutput(work)
	}
	if output < 0 {
		t.Log("compiler journal has no replayable assembly output")
		return
	}
	scratch := t.TempDir()
	replayOutput := filepath.Join(scratch, "replay.o")
	flags := slices.Clone(call.Args)
	flags[output] = replayOutput
	if _, observed := dependencyFlags(call.Args, work); observed {
		flags = compilerDependencyFile(flags, filepath.Join(scratch, "replay.d"))
	}
	got, diagnostics, err := call.captureObject(t.Context(), compiler, flags, replayOutput, scratch, nil)
	t.Logf("compiler replay error=%v, diagnostics=%q, status matches=%t, object matches=%t, diagnostic digest matches=%t",
		err, diagnostics, got.Status == call.Assembly.Status, got.Object == call.Assembly.Object,
		got.Diagnostic == call.Assembly.Diagnostic)
	original, originalErr := os.ReadFile(originalOutput)
	replayed, replayErr := os.ReadFile(replayOutput)
	if originalErr != nil || replayErr != nil {
		t.Logf("read compiler objects: original=%v replay=%v", originalErr, replayErr)
		return
	}
	t.Logf("object sizes: original=%d replay=%d", len(original), len(replayed))
	for i := 0; i < min(len(original), len(replayed), 4096); i += 16 {
		a, b := original[i:min(i+16, len(original))], replayed[i:min(i+16, len(replayed))]
		if !bytes.Equal(a, b) {
			t.Logf("object bytes at offset %d: original=%q replay=%q", i, a, b)
		}
	}
}
