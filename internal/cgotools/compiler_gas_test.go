package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOnlyAssemblySource(t *testing.T) {
	const scratch = "/private/cc1"
	const target = "/work/input.o"
	const source = "input.c"
	const temp = "/private/cc1/ccYY495U.s"
	const rule = target + ": " + source + " \\\n " + temp + "\n"
	if !onlyAssemblySource(rule, scratch, target, source) {
		t.Fatal("ordinary assembler dependency rule rejected")
	}
	for name, data := range map[string]string{
		"different object":    "other" + rule,
		"different file":      strings.Replace(rule, source, "other.c", 1),
		"second target":       rule + rule,
		"missing source":      strings.Replace(rule, source, "", 1),
		"missing temporary":   strings.Replace(rule, temp, "", 1),
		"binary input":        strings.Replace(rule, source, "blob.bin "+source, 1),
		"empty looking input": strings.Replace(rule, source, "\u00a0 "+source, 1),
		"other directory":     strings.Replace(rule, temp, "/elsewhere/ccYY495U.s", 1),
		"traversal":           strings.Replace(rule, temp, "/private/cc1/../cc1/ccYY495U.s", 1),
		"unescaped newline":   strings.Replace(rule, "\\\n", "\n", 1),
		"truncated":           strings.TrimSuffix(rule, "\n"),
	} {
		if onlyAssemblySource(data, scratch, target, source) {
			t.Errorf("accepted %s: %q", name, data)
		}
	}
}

func TestCompilerInlineAssemblyReport(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires a system GCC toolchain")
	}
	cc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("no system GCC")
	}
	resolved, err := filepath.EvalSymlinks(cc)
	if err != nil || !systemGCC.MatchString(resolved) {
		t.Skip("requires a supported system GCC layout")
	}
	for _, source := range []string{"input.c", "input.S"} {
		for _, extra := range []bool{false, true} {
			label := "self-contained"
			if extra {
				label = "nested-include"
			}
			t.Run(source+"/"+label, func(t *testing.T) {
				dir := t.TempDir()
				t.Chdir(dir)
				journal := filepath.Join(dir, "compiler-CC")
				work := compilerWorkDir(journal)
				output := filepath.Join(work, "go-build1", "b321", "sample.o")
				for _, d := range []string{journal, filepath.Dir(output), compilerPreambleDir(work)} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				write := func(name, content string) {
					t.Helper()
					if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				write("value.h", "#define N 1\n")
				contents := "#include \"value.h\"\nint f(void) { __asm__ volatile(\"nop\"); return N; }\n"
				if extra {
					write("other.s", ".incbin \"input.bin\"\n")
					write("input.bin", "A")
					contents += "__asm__(\".data\\n.include \\\"other.s\\\"\\n.text\\n\");\n"
				}
				if source == "input.S" {
					contents = "#include \"value.h\"\n.data\n.byte N\n"
					if extra {
						contents += ".include \"other.s\"\n"
					}
				}
				write(source, contents)
				command := []string{cc}
				conf, err := json.Marshal(compilerConfig{Command: command, Directory: journal, WorkDir: work})
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv(compilerKey+"_CC", string(conf))
				args := []string{compilerAdapter, "CC", "-g", "-o", output, "-c", source}
				var stderr bytes.Buffer
				if code, selected := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &stderr); code != 0 || !selected {
					t.Fatalf("compiler status %d, selected %t: %s", code, selected, stderr.String())
				}
				files, err := filepath.Glob(filepath.Join(journal, "*.json"))
				if err != nil || len(files) != 1 {
					t.Fatalf("expected one record: %v, %v", files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				var c compilerCall
				if err := json.Unmarshal(data, &c); err != nil {
					t.Fatal(err)
				}
				if c.Assembly == nil || !c.Confirmed {
					t.Fatal("missing assembly observation")
				}
				if !c.systemAssembler(command, work) {
					t.Skip("system compiler selected a different assembler or driver")
				}
				if c.Assembly.NoAssemblyInputs == extra {
					t.Fatalf("unexpected assembly proof, external input = %t", extra)
				}
				if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
					t.Fatalf("untouched input: current=%t err=%v", current, err)
				}
				if extra {
					write("input.bin", "B")
				} else {
					write("value.h", "#define N 2\n")
				}
				if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
					t.Fatalf("changed input: current=%t err=%v", current, err)
				}
			})
		}
	}
}

func TestOnlyTheCCompilerRan(t *testing.T) {
	const line = "0.008998 0.000004 cc1 -quiet -m64 -o /private/cc1/ccYY495U.s\n"
	if !compilerOnly(line) {
		t.Fatal("did not recognize the C compiler")
	}
	for _, log := range []string{"", strings.TrimSpace(line), line + line, line + "0.002 0.003 as --64\n", "0.1 0.1 as -quiet\n", "0.1 0.1 cc1plus -quiet\n", "a b cc1 -quiet\n"} {
		if compilerOnly(log) {
			t.Errorf("accepted unrelated or truncated tool log %q", log)
		}
	}
}
