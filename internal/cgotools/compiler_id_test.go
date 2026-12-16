package cgotools

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestCompilerIDProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix shell")
	}
	c := qt.New(t)
	dir := t.TempDir()
	for _, tc := range []struct{ variable, language string }{{"CC", "c"}, {"CXX", "c++"}, {"FC", "f95"}} {
		t.Run(tc.variable, func(t *testing.T) {
			c := qt.New(t)
			probe := []string{"-###", "-x", tc.language, "-c", "-"}
			key := compilerKey + "_" + tc.variable
			t.Setenv(key, "")
			_, selected := Run(t.Context(), probe, nil, io.Discard, io.Discard)
			c.Assert(selected, qt.IsFalse)
			launcher := filepath.Join(dir, tc.variable+" test")
			contents := "#!/bin/sh\n" + `test -z "$` + key + `" || exit 5
echo "$` + tc.variable + ` $*" >&2
exit 3
`
			// #nosec G306 -- The private compiler fixture must be executable.
			c.Assert(os.WriteFile(launcher, []byte(contents), 0700), qt.IsNil)
			journal := filepath.Join(dir, "compiler-"+tc.variable)
			env, err := ConfigureCompiler([]string{tc.variable + "=configured"}, journal, tc.variable, []string{launcher, "omit-this-option"}, "")
			c.Assert(err, qt.IsNil)
			for _, entry := range env {
				if name, value, ok := strings.Cut(entry, "="); ok && (name == key || name == tc.variable) {
					t.Setenv(name, value)
				}
			}
			var output bytes.Buffer
			code, selected := Run(t.Context(), probe, nil, io.Discard, &output)
			c.Assert(selected, qt.IsTrue)
			c.Assert(code, qt.Equals, 3)
			c.Assert(output.String(), qt.Equals, "configured "+strings.Join(probe, " ")+"\n")
			files, err := os.ReadDir(journal)
			c.Assert(err, qt.IsNil)
			c.Assert(files, qt.HasLen, 0)
			for i := range probe {
				wrong := append([]string(nil), probe...)
				wrong[i] = "unknown"
				_, selected = Run(t.Context(), wrong, nil, io.Discard, io.Discard)
				c.Assert(selected, qt.IsFalse)
			}
		})
	}
	c.Assert(compilerProbe([]string{"-###", "-x", "c", "-c", "-", "extra"}), qt.Equals, "")
}
