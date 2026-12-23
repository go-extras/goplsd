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
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
)

// Issue #626: one import without its module made every Go tool fail. The rest
// of the project has to work, and the client has to learn what is missing.
func TestEngineServesAProjectWithAnUnresolvedImport(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), editorFixtureSetup{embedded: true})
	source := filepath.Join(f.root, "remote", "remote.go")
	c.Assert(os.MkdirAll(filepath.Dir(source), 0o700), qt.IsNil)
	write := func(text string) {
		t.Helper()
		c.Assert(os.WriteFile(source, []byte(text), 0o600), qt.IsNil)
	}
	write("package remote\n\nimport \"example.invalid/gone\"\n\n// Use needs the missing module.\nfunc Use() { gone.Call() }\n\n// UnaffectedName is found anyway.\nfunc UnaffectedName() {}\n")

	doctor := f.s.doctor(ctx, bridge.Selection{Root: f.root})
	c.Assert(doctor.Healthy, qt.IsTrue, qt.Commentf("%+v", doctor.Error))
	c.Assert(doctor.Incomplete, qt.IsNotNil)
	c.Assert(doctor.Incomplete.Problems, qt.HasLen, 1)
	c.Assert(doctor.Incomplete.Problems[0].Import, qt.Equals, "example.invalid/gone")
	c.Assert(doctor.Incomplete.Problems[0].Position, qt.Equals, "remote/remote.go:3")

	session, closeSession := nativeClient(t, ctx, f.runtimeDir, f.root)
	defer closeSession()
	call := func(name string, arguments map[string]any) []string {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", contentText(result)))
		var parts []string
		for _, content := range result.Content {
			text, ok := content.(*mcp.TextContent)
			c.Assert(ok, qt.IsTrue)
			parts = append(parts, text.Text)
		}
		return parts
	}
	search := func() []string {
		t.Helper()
		return call("go_search", map[string]any{"query": "UnaffectedName"})
	}

	first := search()
	c.Assert(first, qt.HasLen, 2)
	c.Assert(first[0], qt.Contains, "remote/remote.go:3 imports example.invalid/gone")
	c.Assert(first[1], qt.Contains, "UnaffectedName")
	second := search()
	c.Assert(second, qt.HasLen, 2)
	c.Assert(second[0], qt.Contains, "Unresolved: example.invalid/gone.")
	c.Assert(second[0], qt.Not(qt.Contains), "\n")
	c.Assert(call("go_file_context", map[string]any{"file": source}), qt.HasLen, 1)

	status, err := f.s.status(ctx, Request{}, false)
	c.Assert(err, qt.IsNil)
	c.Assert(status.Manager.Contexts, qt.HasLen, 1)
	c.Assert(status.Manager.Contexts[0].Incomplete, qt.DeepEquals, doctor.Incomplete)
	affected := doctor.Incomplete
	status, err = f.s.status(ctx, Request{}, true)
	c.Assert(err, qt.IsNil)
	c.Assert(status.Manager.Contexts[0].Incomplete, qt.DeepEquals, &contract.Incomplete{Packages: affected.Packages, Affected: affected.Affected})

	report, err := f.s.Search(ctx, bridge.SearchParams{Operation: bridge.SearchOperation, Query: "UnaffectedName", ContextIDs: []string{status.Manager.Contexts[0].ContextID}}, "search")
	c.Assert(err, qt.IsNil)
	c.Assert(report.Complete, qt.IsTrue)
	c.Assert(report.Contexts[0].Incomplete, qt.DeepEquals, affected)

	write("package remote\n\n// UnaffectedName is found anyway.\nfunc UnaffectedName() {}\n")
	repaired := search()
	c.Assert(repaired, qt.HasLen, 2)
	c.Assert(repaired[0], qt.Equals, "All packages of the project are loaded now.")
	c.Assert(search(), qt.HasLen, 1)
}
