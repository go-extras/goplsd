package service

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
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
	wrapper, writeWrapper := cgoCompilerWrapper(t, compiler)
	writeWrapper(0)
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": strconv.Quote(wrapper)}}}})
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

func cgoCompilerWrapper(t *testing.T, compiler string) (string, func(int)) {
	t.Helper()
	c := qt.New(t)
	wrapper := filepath.Join(t.TempDir(), "cc wrapper")
	writeWrapper := func(value int) {
		t.Helper()
		script := "#!/bin/sh\nexec " + compiler + " -DWRAP_N=" + strconv.Itoa(value) + " \"$@\"\n"
		next := wrapper + ".new"
		c.Assert(os.WriteFile(next, []byte(script), 0o700), qt.IsNil) // #nosec G306 -- the wrapper must be executable.
		if previous, err := os.Stat(wrapper); err == nil {
			// Replacement keeps the old size, mode, and mtime.
			c.Assert(os.Chtimes(next, previous.ModTime(), previous.ModTime()), qt.IsNil)
		} else {
			c.Assert(err, qt.ErrorIs, os.ErrNotExist)
		}
		c.Assert(os.Rename(next, wrapper), qt.IsNil)
	}
	return wrapper, writeWrapper
}

// A package can begin using cgo without adding any C-family files.
// A later compiler replacement must invalidate its generated Go types.
func TestEngineInlineCgoRevalidatesTheCompiler(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler wrapper is a shell script")
	}
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler")
	}

	for _, test := range []struct {
		name string
		live bool
	}{{"first attach", false}, {"introduced in a live session", true}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			wrapper, writeWrapper := cgoCompilerWrapper(t, compiler)
			writeWrapper(12)
			f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true,
				profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": strconv.Quote(wrapper)}}}})
			shape := filepath.Join(f.root, "shape", "shape.go")
			use := filepath.Join(f.root, "use", "use.go")
			for _, name := range []string{shape, use} {
				c.Assert(os.MkdirAll(filepath.Dir(name), 0o700), qt.IsNil)
			}
			c.Assert(os.WriteFile(use, []byte(`package use
import "example.com/editorfixture/shape"
var Check [7]byte = shape.Shape
`), 0o600), qt.IsNil)
			const inline = `package shape

/*
#if !defined(WRAP_N)
#error Missing wrapper flag
#endif
*/
import "C"

var Shape [C.WRAP_N]byte
`
			start := inline
			if test.live {
				start = "package shape\nvar Shape [7]byte\n"
			}
			c.Assert(os.WriteFile(shape, []byte(start), 0o600), qt.IsNil)
			session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
			defer closeSession()
			diagnostics := func() string {
				t.Helper()
				result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{use}}})
				c.Assert(err, qt.IsNil)
				c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
				return contentText(result)
			}
			if test.live {
				c.Assert(diagnostics(), qt.Not(qt.Contains), "cannot use")
				_, err := os.Stat(filepath.Join(f.runtimeDir, "engine-gocache"))
				c.Assert(err, qt.ErrorIs, os.ErrNotExist)
				c.Assert(os.WriteFile(shape, []byte(inline), 0o600), qt.IsNil)
			}
			c.Assert(diagnostics(), qt.Contains, "[12]byte")
			writeWrapper(15)
			c.Assert(diagnostics(), qt.Contains, "[15]byte")
		})
	}
}

// Two worktrees of one cgo module with different header contents keep their
// own types on one engine with sharing. References to Go declarations in a
// cgo file map to the original source; a definition of a C name points into
// a generated file in a Go build cache, outside every root.
func TestEngineCgoLocationsAndDivergentWorktrees(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	// The first diagnostic compiles cgo inputs in a cold private Go cache.
	limits.RequestTimeout = time.Minute
	f := newEditorFixtureWith(t, ctx, limits, editorFixtureSetup{embedded: true, sharing: true,
		profiles: map[string]project.Profile{"default": {CGO: "1"}}})
	shape := "package shape\n\n/*\n#cgo CFLAGS: -I${SRCDIR}/../include\n#include \"ext.h\"\n*/\nimport \"C\"\n\n// Shape has a length decided by a header.\nvar Shape [C.EXT_N]byte\n\n// Size returns the length.\nfunc Size() int { return len(Shape) }\n"
	files := map[string]string{
		"shape/shape.go": shape,
		"use/use.go":     "package use\n\nimport \"example.com/editorfixture/shape\"\n\n// Check requires seven elements.\nvar Check [7]byte = shape.Shape\n",
	}
	sibling := t.TempDir()
	for root, header := range map[string]string{f.root: "#define EXT_N 7\n", sibling: "#define EXT_N 9\n"} {
		all := map[string]string{"include/ext.h": header}
		maps.Copy(all, files)
		if root == sibling {
			for _, name := range []string{"go.mod", "api.go", "external.go"} {
				data, err := os.ReadFile(filepath.Join(f.root, name)) // #nosec G304 -- the test copies its own fixture.
				c.Assert(err, qt.IsNil)
				all[name] = string(data)
			}
		}
		for name, text := range all {
			path := filepath.Join(root, filepath.FromSlash(name))
			c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
			c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
		}
	}
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: sibling, Discovery: "none",
		Profiles: map[string]project.Profile{"default": {CGO: "1"}}}}).Error, qt.IsNil)

	diagnostics := func(root string) string {
		t.Helper()
		session, closeSession := nativeClient(t, ctx, f.runtimeDir, root)
		defer closeSession()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": []string{filepath.Join(root, "use", "use.go")}}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		return contentText(result)
	}
	c.Assert(diagnostics(f.root), qt.Not(qt.Contains), "cannot use")
	c.Assert(diagnostics(sibling), qt.Contains, "[9]byte")
	c.Assert(os.WriteFile(filepath.Join(f.root, "include", "ext.h"), []byte("#define EXT_N 11\n"), 0o600), qt.IsNil)
	c.Assert(diagnostics(f.root), qt.Contains, "[11]byte")
	c.Assert(diagnostics(sibling), qt.Contains, "[9]byte")

	client, _, _ := openEditorAt(t, ctx, f, sibling, "cgo editor", "Disk")
	uri := keeper.FileURI(filepath.Join(sibling, "shape", "shape.go"))
	position := func(fragment string, offset int) map[string]int {
		index := strings.Index(shape, fragment) + offset
		return map[string]int{"line": strings.Count(shape[:index], "\n"), "character": index - strings.LastIndex(shape[:index], "\n") - 1}
	}
	var references []struct {
		URI   string `json:"uri"`
		Range struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
		} `json:"range"`
	}
	var raw json.RawMessage
	c.Assert(client.Call(ctx, "textDocument/references", map[string]any{"textDocument": map[string]any{"uri": uri},
		"position": position("var Shape", 4), "context": map[string]bool{"includeDeclaration": true}}, &raw), qt.IsNil)
	c.Assert(json.Unmarshal(raw, &references), qt.IsNil)
	lines := map[string][]int{}
	for _, reference := range references {
		lines[filepath.Base(reference.URI)] = append(lines[filepath.Base(reference.URI)], reference.Range.Start.Line)
		c.Assert(strings.HasPrefix(reference.URI, keeper.FileURI(sibling)+"/"), qt.IsTrue, qt.Commentf("%s", reference.URI))
	}
	c.Assert(lines["shape.go"], qt.DeepEquals, []int{9, 12})
	c.Assert(lines["use.go"], qt.DeepEquals, []int{5})

	var definition []struct {
		URI string `json:"uri"`
	}
	c.Assert(client.Call(ctx, "textDocument/definition", map[string]any{"textDocument": map[string]any{"uri": uri},
		"position": position("C.EXT_N", 2)}, &raw), qt.IsNil)
	c.Assert(json.Unmarshal(raw, &definition), qt.IsNil)
	c.Assert(definition, qt.HasLen, 1)
	for _, root := range []string{f.root, sibling} {
		c.Assert(strings.HasPrefix(definition[0].URI, keeper.FileURI(root)+"/"), qt.IsFalse, qt.Commentf("%s", definition[0].URI))
	}
	// Editor sessions keep the shared build cache, so the generated file is
	// there; a manager session's would be in its private cache.
	c.Assert(filepath.Base(definition[0].URI), qt.Not(qt.Equals), "shape.go")
}

// A cgo profile whose C compiler is missing is refused at attach. Without
// the check, gopls reported the compiler only as package errors and kept
// answering navigation from a partial analysis.
func TestEngineRefusesACgoProfileWithoutItsCompiler(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	missing := filepath.Join(t.TempDir(), "absent", "cc")
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true,
		profiles: map[string]project.Profile{"default": {CGO: "1", Env: map[string]string{"CC": missing}}}})
	c.Assert(os.MkdirAll(filepath.Join(f.root, "wrap"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(f.root, "wrap", "wrap.go"), []byte("package wrap\n\n// #define N 1\nimport \"C\"\n\n// N comes from C.\nconst N = C.N\n"), 0o600), qt.IsNil)

	session, err := connectNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	if err == nil {
		defer func() { c.Check(session.Close(), qt.IsNil) }()
		_, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Marker"}})
	}
	c.Assert(err, qt.IsNotNil)
	c.Assert(failureCode(err), qt.Equals, string(contract.CodeWorkspaceLoadFailed), qt.Commentf("%v", err))
}
