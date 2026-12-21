package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
			if suffix == ".c" {
				source = "const char *message = \"check asm inputs\";\n" + source
			}
			if err := os.WriteFile(name, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			journal := filepath.Join(root, "journal")
			work := compilerWorkDir(journal)
			object := filepath.Join(work, "go-build1", "b001", "output.o")
			for _, dir := range []string{journal, filepath.Dir(object), compilerPreambleDir(work)} {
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
