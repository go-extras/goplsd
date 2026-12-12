package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
)

// A go.work workspace of two modules on the engine with sharing: references
// cross modules and include test variants, a profile with a build tag sees
// its own files, an import error and a dependency change are reported and
// recover.
func TestEngineWorkspaceTransitions(t *testing.T) {
	runWorkspaceTransitions(t, editorFixtureSetup{embedded: true, sharing: true})
}

// The private backend behaves the same way.
func TestNativeWorkspaceTransitions(t *testing.T) { runWorkspaceTransitions(t, editorFixtureSetup{}) }

func runWorkspaceTransitions(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	setup.profiles = map[string]project.Profile{"default": {}, "special": {Tags: []string{"special"}}}
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(f.root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil) // #nosec G703 -- fixed fixture names.
	}
	write("go.work", "go 1.26.11\n\nuse (\n\t.\n\t./lib\n\t./app\n)\n")
	write("lib/go.mod", "module example.com/lib\n\ngo 1.26.11\n")
	write("lib/lib.go", "package lib\n\n// Exported is used by the app module.\nfunc Exported() int { return 1 }\n")
	write("lib/lib_test.go", "package lib\n\nimport \"testing\"\n\nfunc TestExported(t *testing.T) { _ = Exported() }\n")
	write("lib/special.go", "//go:build special\n\npackage lib\n\n// SpecialOnly exists only with the special tag.\nfunc SpecialOnly() {}\n")
	write("app/go.mod", "module example.com/app\n\ngo 1.26.11\n\nrequire example.com/lib v0.0.0\n")
	write("app/app.go", "package app\n\nimport \"example.com/lib\"\n\n// Value calls the library.\nfunc Value() int { return lib.Exported() }\n")

	call := func(profile, tool string, arguments map[string]any) string {
		t.Helper()
		session, closeSession := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Profile: profile})
		defer closeSession()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s: %s", tool, contentText(result)))
		return contentText(result)
	}
	lib := filepath.Join(f.root, "lib", "lib.go")
	app := filepath.Join(f.root, "app", "app.go")

	// References cross modules and include the test variant.
	references := call("default", "go_symbol_references", map[string]any{"file": lib, "symbol": "Exported"})
	c.Assert(references, qt.Contains, "app.go")
	c.Assert(references, qt.Contains, "lib_test.go")

	// Each profile sees the files of its build tags.
	c.Assert(call("default", "go_search", map[string]any{"query": "SpecialOnly"}), qt.Not(qt.Contains), "special.go")
	c.Assert(call("special", "go_search", map[string]any{"query": "SpecialOnly"}), qt.Contains, "special.go")

	// An import error is reported and recovers.
	write("app/app.go", "package app\n\nimport \"example.com/lib/missing\"\n\n// Value calls the library.\nfunc Value() int { return missing.Exported() }\n")
	c.Assert(call("default", "go_diagnostics", map[string]any{"files": []string{app}}), qt.Contains, "missing")
	write("app/app.go", "package app\n\nimport \"example.com/lib\"\n\n// Value calls the library.\nfunc Value() int { return lib.Exported() }\n")
	c.Assert(call("default", "go_diagnostics", map[string]any{"files": []string{app}}), qt.Not(qt.Contains), "missing")

	// A dependency change reaches its dependent module, and back.
	write("lib/lib.go", "package lib\n\n// Exported is used by the app module.\nfunc Exported(scale int) int { return scale }\n")
	c.Assert(call("default", "go_diagnostics", map[string]any{"files": []string{app}}), qt.Contains, "not enough arguments")
	write("lib/lib.go", "package lib\n\n// Exported is used by the app module.\nfunc Exported() int { return 1 }\n")
	c.Assert(call("default", "go_diagnostics", map[string]any{"files": []string{app}}), qt.Not(qt.Contains), "not enough arguments")
}
