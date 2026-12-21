package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

func appleAction(t *testing.T, code string, extra ...string) (string, []string) {
	t.Helper()
	compiler := []string{appleTool(t, "--find", "clang")}
	sdk := appleTool(t, "--sdk", "macosx", "--show-sdk-path")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	journal := filepath.Join(root, "compiler-CC")
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build123")
	out := filepath.Join(build, "b001", "test.o")
	for _, dir := range []string{"early/sub", "late/sub", journal, filepath.Dir(out), compilerPreambleDir(work)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		"test.c": code, "late/outer.h": "#include <sub/chosen.h>\n", "late/sub/chosen.h": "#define ANSWER 1\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if f, err := observeCompilerFile(t.Context(), filepath.Join(root, "test.c")); err != nil || f.Proof == (watch.FileDigestProof{}) {
		t.Skip("requires a local filesystem with change generations")
	}
	conf, err := json.Marshal(compilerConfig{Command: compiler, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(conf))
	args := []string{compilerAdapter, "CC", "-g", "-Iearly", "-I", "late", "-isysroot", sdk, "-I", filepath.Dir(out)}
	args = append(args, extra...)
	args = append(args, "-o", out, "-c", "test.c")
	var stderr bytes.Buffer
	if rc, ok := runCompiler(t.Context(), args, bytes.NewReader(nil), io.Discard, &stderr); rc != 0 || !ok {
		t.Fatalf("compiler status %d, selected %t: %s", rc, ok, stderr.String())
	}
	if err := os.RemoveAll(build); err != nil {
		t.Fatal(err)
	}
	return journal, compiler
}

func TestAppleClangSelection(t *testing.T) {
	for _, test := range []struct{ name, earlier, code string }{
		{"include", "early/sub/chosen.h", "#include <outer.h>\nint answer = ANSWER;\n"},
		{"exists", "early/sub/missing.h", "#if __has_include(<sub/missing.h>)\nint a;\n#else\nint b;\n#endif\n"},
		{"system", "early/stdio.h", "#include <stdio.h>\nint answer;\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal, cmd := appleAction(t, test.code)
			var v CompilerVerifier
			for i := range 2 {
				if ok, err := v.Current(t.Context(), journal, cmd); err != nil || !ok || v.proof == nil || len(v.replay) != 0 {
					t.Fatalf("pass %d: current %t, %v, proof %t, replay %d", i, ok, err, v.proof != nil, len(v.replay))
				}
			}
			if err := os.WriteFile(test.earlier, []byte("#define ANSWER 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if ok, err := v.Current(t.Context(), journal, cmd); ok || err != nil {
				t.Fatalf("earlier candidate: current %t, %v", ok, err)
			}
		})
	}
}
