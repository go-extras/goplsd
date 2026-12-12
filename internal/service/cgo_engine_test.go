package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// The engine follows every C input of a cgo package: a header outside the
// package directory, a header inside it and a compiler wrapper replaced at
// the same path. The go command's build cache misses the first and the
// last, so each would otherwise leave a stale array length.
func TestEngineCgoInputsInvalidateGeneratedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler wrapper is a shell script")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	wrapper := filepath.Join(t.TempDir(), "cc-wrapper")
	writeWrapper := func(value int) {
		t.Helper()
		script := "#!/bin/sh\nexec " + compiler + " -DWRAP_N=" + strconv.Itoa(value) + " \"$@\"\n"
		c.Assert(os.WriteFile(wrapper, []byte(script), 0o700), qt.IsNil) // #nosec G306 -- the wrapper must be executable.
	}
	writeWrapper(0)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": wrapper}}}})
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(f.root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
	}
	write("include/ext.h", "#define EXT_N 7\n")
	write("shape/local.h", "#define LOCAL_N 0\n")
	write("shape/shape.go", "package shape\n\n/*\n#cgo CFLAGS: -I${SRCDIR}/../include\n#include \"ext.h\"\n#include \"local.h\"\n*/\nimport \"C\"\n\n// Shape has a length decided by C inputs.\nvar Shape [C.EXT_N + C.LOCAL_N + C.WRAP_N]byte\n")
	write("use/use.go", "package use\n\nimport \"example.com/editorfixture/shape\"\n\n// Check requires seven elements.\nvar Check [7]byte = shape.Shape\n")

	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	use := filepath.Join(f.root, "use", "use.go")
	length := func(want string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{use}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		text := contentText(result)
		if want == "" {
			c.Assert(text, qt.Not(qt.Contains), "cannot use", qt.Commentf("%s", text))
		} else {
			c.Assert(text, qt.Contains, "["+want+"]byte", qt.Commentf("%s", text))
		}
	}
	length("")
	write("include/ext.h", "#define EXT_N 12\n")
	length("12")
	write("shape/local.h", "#define LOCAL_N 1\n")
	length("13")
	writeWrapper(2)
	length("15")
	write("include/ext.h", "#define EXT_N 7\n")
	write("shape/local.h", "#define LOCAL_N 0\n")
	writeWrapper(0)
	length("")

	// A deleted header is reported, not served from the cache.
	c.Assert(os.Remove(filepath.Join(f.root, "include", "ext.h")), qt.IsNil)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{filepath.Join(f.root, "shape", "shape.go")}}})
	c.Assert(err, qt.IsNil)
	c.Assert(contentText(result), qt.Contains, "ext.h")
	write("include/ext.h", "#define EXT_N 7\n")
	length("")
}
