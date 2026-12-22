package cgotools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// shimFixture runs the kinds of action that Go runs for one cgo package with
// its default compiler: C, assembly and the link that lists dynamic imports.
type shimFixture struct {
	t               *testing.T
	journal, output string
	compiler        []string
}

func newShimFixture(t *testing.T, compiler string) *shimFixture {
	t.Helper()
	appleTool(t, "--find", "clang")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	f := &shimFixture{t: t, journal: filepath.Join(root, "compiler-CC"), compiler: []string{compiler}}
	work := compilerWorkDir(f.journal)
	f.output = filepath.Join(work, "go-build123", "b001")
	for _, dir := range []string{"early", "late", "none", "lib", f.journal, f.output, compilerPreambleDir(work)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", compilerPreambleDir(work))
	f.write("late/value.h", "#define VALUE 1\n")
	f.write("main.c", "#include <value.h>\nint entry(void);\nint main(void) { return entry() + VALUE; }\n")
	f.write("entry.S", "#include <value.h>\n/* Return .include */\n.globl _entry\n_entry:\n\t.long VALUE\n\tret\n")
	f.write("lib/sample.c", "int sample(void) { return 1; }\n")
	f.run("/usr/bin/clang", "-c", "lib/sample.c", "-o", "lib/sample.o")
	f.run("/usr/bin/ar", "rcs", "lib/libsample.a", "lib/sample.o")
	conf, err := json.Marshal(compilerConfig{Command: f.compiler, Directory: f.journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(conf))
	return f
}

func (f *shimFixture) write(name, text string) {
	f.t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *shimFixture) run(name string, args ...string) {
	f.t.Helper()
	// #nosec G204 -- Fixed system tools on files that this test created.
	if out, err := exec.CommandContext(f.t.Context(), name, args...).CombinedOutput(); err != nil {
		f.t.Fatalf("%s: %v: %s", name, err, out)
	}
}

func (f *shimFixture) object(name string) string { return filepath.Join(f.output, name+".o") }

func (f *shimFixture) compile(source string, flags ...string) {
	f.t.Helper()
	args := append([]string{compilerAdapter, "CC", "-I", "early", "-I", "late", "-fPIC", "-pthread", "-g", "-O2"}, flags...)
	runAppleAction(f.t, append(args, "-o", f.object(source), "-c", source))
}

func (f *shimFixture) link(flags ...string) {
	f.t.Helper()
	args := []string{compilerAdapter, "CC", "-o", f.object("_cgo_"), f.object("main.c"), f.object("entry.S"), "-g", "-O2"}
	runAppleAction(f.t, append(args, flags...))
}

// build records a complete package and removes Go's scratch files, as Go does.
func (f *shimFixture) build(flags ...string) {
	f.t.Helper()
	f.compile("main.c", flags...)
	f.compile("entry.S", flags...)
	f.link(append([]string{"-L", filepath.Join(filepath.Dir(f.journal), "none"), "-L", filepath.Join(filepath.Dir(f.journal), "lib"), "-lsample"}, flags...)...)
	f.finish()
}

func (f *shimFixture) finish() {
	f.t.Helper()
	if err := os.RemoveAll(filepath.Dir(f.output)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *shimFixture) stale(v *CompilerVerifier) {
	f.t.Helper()
	if ok, err := v.Current(f.t.Context(), f.journal, f.compiler); ok || err != nil {
		f.t.Fatalf("after the change: current %t, %v", ok, err)
	}
}

func TestXcodeShimPackage(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*shimFixture)
	}{
		{"header", func(f *shimFixture) { f.write("late/value.h", "#define VALUE 2\n") }},
		{"earlier header", func(f *shimFixture) { f.write("early/value.h", "#define VALUE 1\n") }},
		{"assembly source", func(f *shimFixture) {
			f.write("entry.S", ".globl _entry\n_entry:\n\tret\n")
		}},
		{"library", func(f *shimFixture) {
			f.write("lib/sample.c", "int sample(void) { return 2; }\n")
			f.run("/usr/bin/clang", "-c", "lib/sample.c", "-o", "lib/sample.o")
			f.run("/usr/bin/ar", "rcs", "lib/libsample.a", "lib/sample.o")
		}},
		{"earlier library", func(f *shimFixture) { f.run("/bin/cp", "lib/libsample.a", "none/libsample.a") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newShimFixture(t, xcodeShim)
			f.build()
			v := appleHit(t, f.journal, f.compiler)
			test.change(f)
			f.stale(v)
		})
	}
}

// The SDK of the selected developer directory is a link to one version.
func TestAppleClangLinkedSDK(t *testing.T) {
	f := newShimFixture(t, appleTool(t, "--find", "clang"))
	root := filepath.Dir(f.journal)
	for _, name := range []string{"one", "two"} {
		if err := os.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(makeHeaderSDK(t, filepath.Join(root, name), "#define ANSWER 1\n"), name+".sdk"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("one.sdk", "current.sdk"); err != nil {
		t.Fatal(err)
	}
	f.write("sdk.c", "#include <alias.h>\n#include <real/first.h>\nint answer = ANSWER;\n")
	f.compile("sdk.c", "-isysroot", filepath.Join(root, "current.sdk"))
	f.finish()
	v := appleHit(t, f.journal, f.compiler)
	if err := os.Symlink("two.sdk", "next.sdk"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("next.sdk", "current.sdk"); err != nil {
		t.Fatal(err)
	}
	// The files are equal, but they belong to another SDK now.
	f.stale(v)
}

// An assembler directive can read a file that no preprocessor reports.
func TestXcodeShimAssemblyDirectives(t *testing.T) {
	for _, test := range []struct{ name, code string }{
		{"incbin", ".data\n.incbin \"late/data\"\n"},
		{"include", ".include \"late/data\"\n"},
		{"macro", ".macro read d\n.\\d \"late/data\"\n.endm\nread incbin\n"},
		{"expansion", "#define READ(a, b) .a ## b\n.data\nREAD(inc, bin) \"late/data\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newShimFixture(t, xcodeShim)
			f.write("late/data", ".long 1\n")
			f.write("entry.S", test.code)
			f.compile("main.c")
			f.compile("entry.S")
			f.finish()
			var v CompilerVerifier
			for range 2 {
				if ok, err := v.Current(t.Context(), f.journal, f.compiler); !ok || err != nil || v.proof == nil || len(v.replay) != 1 {
					t.Fatalf("current %t, %v, proof %t, replay %d", ok, err, v.proof != nil, len(v.replay))
				}
			}
			f.write("late/data", ".long 2\n")
			f.stale(&v)
		})
	}
}

// Options that select other link inputs keep the comparison with the driver.
func TestXcodeShimLinkOptions(t *testing.T) {
	f := newShimFixture(t, xcodeShim)
	f.compile("main.c")
	f.compile("entry.S")
	f.link("-Wl,-dead_strip")
	f.finish()
	var v CompilerVerifier
	if ok, err := v.Current(t.Context(), f.journal, f.compiler); !ok || err != nil || v.proof == nil || len(v.replay) != 1 {
		t.Fatalf("current %t, %v, proof %t, replay %d", ok, err, v.proof != nil, len(v.replay))
	}
}
