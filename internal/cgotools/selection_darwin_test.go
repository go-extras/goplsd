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

	"github.com/go-extras/goplsd/internal/watch"
)

func appleTool(t *testing.T, args ...string) string {
	t.Helper()
	// #nosec G204 -- Both invocations have constant SDK or compiler discovery arguments.
	data, err := exec.CommandContext(t.Context(), "/usr/bin/xcrun", args...).Output()
	if err != nil {
		t.Skip("requires Apple developer tools")
	}
	p, err := filepath.EvalSymlinks(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func appleAction(t *testing.T, source, code string, extra ...string) (string, []string) {
	t.Helper()
	compiler := []string{appleTool(t, "--find", "clang")}
	sdk := appleTool(t, "--sdk", "macosx", "--show-sdk-path")
	if selectionTarget(compiler) == "" {
		t.Skip("requires a system Clang installation")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	journal := filepath.Join(root, "compiler-CC")
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build123")
	out := filepath.Join(build, "b001", "test.o")
	for _, dir := range []string{"early/sub", "late/sub", journal, filepath.Dir(out), compilerPreambleDir(work)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	arch := "arm64"
	if runtime.GOARCH == "amd64" {
		arch = "x86_64"
	}
	if source == "sdk-alias" {
		sdk = makeHeaderSDK(t, root, code)
		source, code = "test.c", "#include <alias.h>\nint answer = ANSWER;\n"
	}
	t.Setenv("TMPDIR", compilerPreambleDir(work))
	source, preamble := appleSource(t, root, work, out, source, code)
	if f, err := observeCompilerFile(t.Context(), filepath.Join(root, "late", "outer.h")); err != nil || f.Proof == (watch.FileDigestProof{}) {
		t.Skip("requires a local filesystem with change generations")
	}
	conf, err := json.Marshal(compilerConfig{Command: compiler, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(conf))
	flags := []string{"-g", "-I" + filepath.Join(root, "early"), "-I", filepath.Join(root, "late"),
		"-arch", arch, "-isysroot", sdk, "-I", filepath.Dir(out)}
	flags = append(flags, extra...)
	args := []string{compilerAdapter, "CC"}
	if preamble != "" {
		args = append(args, "-E", "-dM")
		args = append(args, flags...)
		args = append(args, preamble)
	} else {
		args = append(args, flags...)
		args = append(args, "-o", out, "-c", source)
	}
	runAppleAction(t, args)
	t.Chdir(root)
	if preamble != "" {
		if err := os.Remove(preamble); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(build); err != nil {
		t.Fatal(err)
	}
	return journal, compiler
}

func appleSource(t *testing.T, root, work, out, source, code string) (string, string) {
	t.Helper()
	var preamble string
	switch source {
	case "subframework":
		parent := filepath.Join("Bundled.framework", "Headers")
		if err := os.MkdirAll(parent, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parent, "main.h"), []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
		source, code = "framework.c", "#include \"Bundled.framework/Headers/main.h\"\n"
	case "generated":
		t.Chdir(filepath.Dir(out))
		if err := os.WriteFile("generated.h", []byte("#include <outer.h>\n"), 0600); err != nil {
			t.Fatal(err)
		}
		source = "generated.cgo2.c"
	case "preamble":
		preamble = filepath.Join(compilerPreambleDir(work), "cgo-gcc-input-123.c")
		source = preamble
	}
	for path, body := range map[string]string{
		source:                                 code,
		filepath.Join(root, "late", "outer.h"): "#include <sub/chosen.h>\n",
		filepath.Join(root, "late", "sub", "chosen.h"): "#define ANSWER 1\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return source, preamble
}

func runAppleAction(t *testing.T, args []string) {
	t.Helper()
	var stderr bytes.Buffer
	if rc, ok := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &stderr); rc != 0 || !ok {
		t.Fatalf("compiler status %d, selected %t: %s", rc, ok, stderr.String())
	}
}

func appleHit(t *testing.T, journal string, cmd []string) *CompilerVerifier {
	t.Helper()
	var v CompilerVerifier
	for i := range 2 {
		before := v.proof
		if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof == nil || len(v.replay) > 0 {
			t.Fatalf("pass %d: current %t, %v, proof %t, replay %d", i, ok, err, v.proof != nil, len(v.replay))
		}
		if i > 0 && before != v.proof {
			t.Fatal("the second request rebuilt the proof")
		}
	}
	return &v
}

func TestAppleClangSelection(t *testing.T) {
	for _, test := range []struct{ name, earlier, code string }{
		{"include", "early/sub/chosen.h", "#include <outer.h>\nint answer = ANSWER;\n"},
		{"exists", "early/sub/missing.h", "#if __has_include(<sub/missing.h>)\nint a;\n#else\nint b;\n#endif\n"},
		{"system", "early/stdio.h", "#include <stdio.h>\nint answer;\n"},
		{"integers", "early/stdint.h", "#include <stdint.h>\nint answer;\n"},
		{"thread", "early/pthread.h", "#include <pthread.h>\nint answer;\n"},
		{"resolver", "early/resolv.h", "#include <resolv.h>\nint answer;\n"},
		{"allocation", "early/stdlib.h", "#include <stdlib.h>\nint answer;\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal, cmd := appleAction(t, "test.c", test.code)
			v := appleHit(t, journal, cmd)
			if err := os.WriteFile(test.earlier, []byte("#define ANSWER 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
				t.Fatalf("earlier candidate: current %t, %v", ok, err)
			}
		})
	}
}

func TestAppleClangPrivateSources(t *testing.T) {
	for _, test := range []struct{ name, code string }{
		{"generated", "#include \"generated.h\"\nint v = ANSWER;\n"},
		{"preamble", "#include <outer.h>\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal, cmd := appleAction(t, test.name, test.code)
			v := appleHit(t, journal, cmd)
			header := "late/sub/chosen.h"
			st, err := os.Stat(header)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(header, []byte("#define ANSWER 2\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(header, st.ModTime(), st.ModTime()); err != nil {
				t.Fatal(err)
			}
			if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
				t.Fatalf("same-size external rewrite: current %t, %v", ok, err)
			}
		})
	}
}

func TestAppleClangReplayFallback(t *testing.T) {
	for _, test := range []struct {
		name, env, code string
		flags           []string
	}{
		{"environment", "CPATH", "int v;\n", nil},
		{"forced-header", "", "int v;\n", []string{"-include", "late/outer.h"}},
		{"config", "", "int v;\n", []string{"--no-default-config"}},
		{"indirect", "", "#define SEARCH(x) __has_include(x)\n#if SEARCH(\"other.h\")\nint v;\n#endif\n", nil},
		{"pasted", "", "#define CAT(a,b) a ## b\n#if CAT(__has_,include)(\"other.h\")\nint v;\n#endif\n", nil},
		{"assembly", "", "__asm__(\".text\");\n", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.env != "" {
				t.Setenv(test.env, "")
			}
			journal, cmd := appleAction(t, "test.c", test.code, test.flags...)
			var v CompilerVerifier
			if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof != nil {
				t.Fatalf("full replay: current %t, %v, proof %t", ok, err, v.proof != nil)
			}
		})
	}
}

func TestAppleClangSelectedFilesOnly(t *testing.T) {
	journal, cmd := appleAction(t, "test.c", "#include <outer.h>\nint v = ANSWER;\n")
	v := appleHit(t, journal, cmd)
	proof := v.proof
	if err := os.WriteFile("unused", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof != proof {
		t.Fatalf("unrelated file current %t, %v, same proof %t", ok, err, proof == v.proof)
	}
	files, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("found %d compiler records, %v", len(files), err)
	}
	if err := os.WriteFile(files[0], []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); ok || err == nil {
		t.Fatalf("rewritten journal: current %t, %v", ok, err)
	}
}

func TestAppleClangPreambleReservation(t *testing.T) {
	journal, cmd := appleAction(t, "preamble", "#include <outer.h>\n")
	v := appleHit(t, journal, cmd)
	dir := compilerPreambleDir(compilerWorkDir(journal))
	if err := os.WriteFile(filepath.Join(dir, "cgo-gcc-input-123"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); ok {
		t.Fatalf("unavailable preamble stem returned current, %v", err)
	}
}

func TestAppleClangSubframework(t *testing.T) {
	// In addition to the SDK, Clang searches the parent framework's
	// own Frameworks subdirectory, even without an explicit -F flag.
	journal, cmd := appleAction(t, "subframework", "#if __has_include(<Sub/value.h>)\nint x=456;\n#else\nint x=123;\n#endif\n")
	var v CompilerVerifier
	if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil {
		t.Fatalf("initial verification: current %t, %v", ok, err)
	}
	dir := filepath.Join("Bundled.framework", "Frameworks", "Sub.framework", "Headers")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "value.h"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := CompilerCurrent(t.Context(), journal, cmd); ok || err != nil {
		t.Fatalf("full replay after adding a subframework: current %t, %v", ok, err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
		t.Fatalf("retained replay after adding a subframework: current %t, %v", ok, err)
	}
}

func TestAppleClangMixedJournal(t *testing.T) {
	journal, cmd := appleAction(t, "test.c", "int checked;\n")
	build := filepath.Join(compilerWorkDir(journal), "go-build456")
	if err := os.MkdirAll(build, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("check.h", []byte("#if __has_include(\"new.h\")\nint x=456;\n#else\nint x=123;\n#endif\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A forced header keeps this second action on the replay path.
	runAppleAction(t, []string{compilerAdapter, "CC", "-isysroot", appleTool(t, "--sdk", "macosx", "--show-sdk-path"),
		"-include", "check.h", "-o", filepath.Join(build, "test.o"), "-c", "test.c"})
	if err := os.RemoveAll(build); err != nil {
		t.Fatal(err)
	}
	var v CompilerVerifier
	for range 2 {
		if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof == nil || len(v.replay) != 1 {
			t.Fatalf("mixed journal: current %t, %v, proof %t, replay %d", ok, err, v.proof != nil, len(v.replay))
		}
	}
	if err := os.WriteFile("new.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
		t.Fatalf("new candidate in replayed action: current %t, %v", ok, err)
	}
}

func TestAppleClangConditionalInputs(t *testing.T) {
	const width = "__WCHAR_MAX__ == __INTN_MAX(__WCHAR_WIDTH__)"
	const join = "#define __INTN_MAX(n) __stdint_join3( INT, n, _MAX)\n#define __stdint_join3(a,b,c) a ## b ## c\n"
	const number = "#define INT32_MAX INT32_C(2147483647)\n#define INT32_C(v) (v ## LL)\n"
	const suffix = "#define __int32_c_suffix __INT32_C_SUFFIX__\n"
	const paste = "#define __int_c(v, suffix) __int_c_join(v, suffix)\n#define __int_c_join(a, b) a ## b\n"
	const limit = "#define INT32_MAX INT32_C( 2147483647)\n#define INT32_C(v) __int_c(v, __int32_c_suffix)\n"
	const classic = join + suffix + paste + limit
	for _, test := range []struct {
		name, src, condition string
		want                 bool
	}{
		{"literal integer", join + number, width, true},
		{"integer with a compiler suffix", classic + "#define INT32_C(v) v\n#define INT32_C(v) (v)\n#define INT32_MAX 2147483647\n", width, true},
		{"direct compiler suffix", join + paste + "#define INT56_MAX INT56_C(42)\n#define INT56_C(v) __int_c(v, __INT56_C_SUFFIX__)\n", width, true},
		{"mixed suffixed limit", classic + number, width, true},
		{"direct use of the helper", classic, "__int_c_join(__has_,include)(\"h.h\")", false},
		{"another integer argument", classic + "#define INT32_MAX INT32_C(NAME)\n", width, false},
		{"another integer expansion", classic + "#define INT32_C(v) __int_c_join(__has_,include)\n", width, false},
		{"another integer helper", classic + "#define __int_c(v, suffix) __int_c_join(suffix, v)\n", width, false},
		{"another integer join", classic + "#define __int_c_join(a, b) b ## a\n", width, false},
		{"suffix expansion", classic + "#define __int32_c_suffix NAME\n", width, false},
		{"suffix override", classic + "#define __INT32_C_SUFFIX__ NAME\n", width, false},
		{"only existence", "#define AVAILABLE(a,b) a ## b\n", "!defined(AVAILABLE)", true},
		{"callee token paste", join + number, "__stdint_join3(__has_,inc,lude)(\"h.h\")", false},
		{"different helper", join + "#define __stdint_join3(a,b,c) b ## a ## c\n", width, false},
		{"different limit", join + "#define __INTN_MAX(n) __stdint_join3(__has_, n, include)\n", width, false},
		{"different width", join + "#define __WCHAR_WIDTH__ SPECIAL\n", width, false},
		{"alias result", join + "#define INT32_MAX __has_include\n", width, false},
		{"alias suffix", join + number + "#define MEASURE_LL __has_include\n", width, false},
		{"operator suffix", "#define F(x) (x ## include)\n", "F(__has_)(\"h.h\")", false},
		{"operand suffix", "#define F(include) (include ## include)\n", "F(inc)", false},
		{"unrelated paste", "#define D(x,y) x ## y\n", "defined(D) && D(__has_,include)(\"h.h\")", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := scanHeaderRequests([]byte(test.src))
			if h == nil {
				t.Fatal("unreadable test header")
			}
			h.aliases["__has_include"] = true
			s := new(compilerSelection)
			if got := s.pinCondition(test.condition, "", nil, h.aliases, h.defines, map[string]bool{}); got != test.want {
				t.Fatalf("can retain: got %t, want %t", got, test.want)
			}
		})
	}
}

func makeHeaderSDK(t *testing.T, root, code string) string {
	t.Helper()
	sdk := filepath.Join(root, "lookup.sdk")
	include := filepath.Join(sdk, "usr", "include")
	if err := os.MkdirAll(filepath.Join(include, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdk, "SDKSettings.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(include, "real", "first.h"), []byte(code), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/first.h", filepath.Join(include, "alias.h")); err != nil {
		t.Fatal(err)
	}
	return sdk
}

func TestAppleClangSDKAlias(t *testing.T) {
	t.Run("retarget", func(t *testing.T) {
		journal, cmd := appleAction(t, "sdk-alias", "#define ANSWER 1\n")
		v := appleHit(t, journal, cmd)
		dir := filepath.Join("lookup.sdk", "usr", "include")
		if err := os.WriteFile(filepath.Join(dir, "real", "second.h"), []byte("#define ANSWER 2\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real/second.h", filepath.Join(dir, "next")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "next"), filepath.Join(dir, "alias.h")); err != nil {
			t.Fatal(err)
		}
		if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
			t.Fatalf("changed link: current %t, %v", ok, err)
		}
	})
	t.Run("quoted", func(t *testing.T) {
		const code = "#if __has_include(\"sibling.h\")\n#define ANSWER 2\n#else\n#define ANSWER 1\n#endif\n"
		journal, cmd := appleAction(t, "sdk-alias", code)
		var v CompilerVerifier
		if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof != nil {
			t.Fatalf("quoted sibling: current %t, %v, proof %t", ok, err, v.proof != nil)
		}
	})
}

// Have a replayed action create a previously absent candidate for a
// retained one. Clang emits its compilation database entry during -E,
// so the change lands between the two checks without a timing race.
func TestAppleClangRechecksAfterReplay(t *testing.T) {
	const code = "#if __has_include(<new.h>)\nint x=456;\n#else\nint x=123;\n#endif\n"
	journal, cmd := appleAction(t, "test.c", code)
	build := filepath.Join(compilerWorkDir(journal), "go-build456")
	for _, dir := range []string{build, "reports"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("reports", "dest"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("other.c", []byte("int other;\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runAppleAction(t, []string{compilerAdapter, "CC", "-isysroot", appleTool(t, "--sdk", "macosx", "--show-sdk-path"),
		"-MJ", "dest/new.h", "-o", filepath.Join(build, "other.o"), "-c", "other.c"})
	if err := os.RemoveAll(build); err != nil {
		t.Fatal(err)
	}
	var v CompilerVerifier
	if ok, err := v.Current(t.Context(), journal, cmd); !ok || err != nil || v.proof == nil || len(v.replay) != 1 {
		t.Fatalf("mixed journal: current %t, %v, proof %t, replay %d", ok, err, v.proof != nil, len(v.replay))
	}
	if err := os.Symlink("early", "next"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("next", "dest"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("early/new.h"); !os.IsNotExist(err) {
		t.Fatalf("candidate before replay: %v", err)
	}
	if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
		t.Fatalf("new candidate during replay: current %t, %v", ok, err)
	}
	if _, err := os.Stat("early/new.h"); err != nil {
		t.Fatal(err)
	}
}
