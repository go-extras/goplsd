package bridge

import (
	"context"
	"encoding/json"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

type partialBinding struct {
	Binding
	gaps *contract.Incomplete
}

func (b *partialBinding) Incomplete() *contract.Incomplete { return b.gaps }

func TestNoteIncompleteExplainsOnce(t *testing.T) {
	c := qt.New(t)
	client := &connection{}
	binding := &partialBinding{gaps: &contract.Incomplete{Packages: 9, Affected: 2, AffectedPackages: []string{"m/a", "m/b"},
		Problems: []contract.PackageProblem{
			{Package: "m/a", Position: "a/a.go:3", Import: "x.test/gone", Reason: "its module is not in the module cache", Repair: "go mod download x.test/gone@v1.0.0"},
			{Package: "m/b", Position: "b/b.go:1", Reason: "expected 'package'"},
		}}}
	ask := func(tool, contextID string, failed bool) string {
		result := &mcp.CallToolResult{IsError: failed, Content: []mcp.Content{&mcp.TextContent{Text: "answer"}}}
		client.noteIncomplete(result, binding, tool, contextID)
		if len(result.Content) == 1 {
			return ""
		}
		c.Assert(result.Content, qt.HasLen, 2)
		note, ok := result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		return note.Text
	}
	c.Check(ask("go_search", "one", true), qt.Equals, "")
	const start = "Incomplete project: 2 of 9 packages are not completely loaded, so results from them can be missing."
	const explained = start + "\n- a/a.go:3 imports x.test/gone: its module is not in the module cache (try go mod download x.test/gone@v1.0.0)" +
		"\n- b/b.go:1: expected 'package'\nAffected packages: m/a, m/b"
	c.Check(ask("go_file_context", "one", false), qt.Equals, explained)
	c.Check(ask("go_file_context", "one", false), qt.Equals, "")
	c.Check(ask("go_symbol_references", "one", false), qt.Equals, start+" Unresolved: x.test/gone and 1 more.")
	c.Check(ask("go_search", "two", false), qt.Equals, explained)

	binding.gaps = &contract.Incomplete{Packages: 9, Affected: 1, AffectedPackages: []string{"m/b"}, Problems: binding.gaps.Problems[1:]}
	c.Check(ask("go_search", "one", false), qt.Equals, "Incomplete project: 1 of 9 packages are not completely loaded, so results from them can be missing."+
		"\n- b/b.go:1: expected 'package'\nAffected packages: m/b")
	binding.gaps = nil
	c.Check(ask("go_file_context", "one", false), qt.Equals, "All packages of the project are loaded now.")
	c.Check(ask("go_search", "one", false), qt.Equals, "")
	c.Check(ask("go_search", "three", false), qt.Equals, "")
}

func TestLostExplanationIsRepeated(t *testing.T) {
	c := qt.New(t)
	client := &connection{}
	gaps := &contract.Incomplete{Packages: 2, Affected: 1, AffectedPackages: []string{"m/a"}, Problems: []contract.PackageProblem{{Package: "m/a", Reason: "broken"}}}
	binding := &partialBinding{gaps: gaps}
	ask := func() (string, func()) {
		result := &mcp.CallToolResult{}
		forget := client.noteIncomplete(result, binding, "go_file_context", "one")
		if len(result.Content) == 0 {
			return "", forget
		}
		note, ok := result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		return note.Text, forget
	}
	for range 2 {
		note, forget := ask()
		c.Check(note, qt.Equals, gaps.Explain())
		forget()
	}
	_, _ = ask()
	binding.gaps = nil
	_, forget := ask()
	// A later answer has told more than the lost one.
	binding.gaps = &contract.Incomplete{Packages: 3, Affected: 1}
	_, _ = ask()
	forget()
	note, _ := ask()
	c.Check(note, qt.Equals, "")
}

type searchRouter struct {
	*testRouter
	entries []SearchContext
}

func (r *searchRouter) Search(context.Context, SearchParams, string) (SearchReport, error) {
	return SearchReport{Operation: SearchOperation, Contexts: r.entries}, nil
}

// A model may read only the text, so the text names a result with a gap too.
func TestSearchTellsAboutIncompleteProjects(t *testing.T) {
	gaps := &contract.Incomplete{Packages: 9, Affected: 2}
	for _, test := range []struct {
		name    string
		entries []SearchContext
		want    string
	}{
		{"complete", []SearchContext{{State: "completed"}, {State: "failed"}}, "Workspace symbol search completed in 1 of 2 selected contexts."},
		{
			"incomplete", []SearchContext{{State: "completed", Incomplete: gaps}, {State: "completed"}},
			"Workspace symbol search completed in 2 of 2 selected contexts. Matches can be missing in 1 of them, because some packages of the project did not load. The field incomplete gives the reasons.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			client := &connection{router: &searchRouter{testRouter: &testRouter{}, entries: test.entries}}
			result, err := client.search(t.Context(), json.RawMessage(`{"operation":"workspace_symbols","contextIds":["a","b"],"query":"X"}`), 0)
			c.Assert(err, qt.IsNil)
			c.Assert(result.Content, qt.HasLen, 1)
			text, ok := result.Content[0].(*mcp.TextContent)
			c.Assert(ok, qt.IsTrue)
			c.Assert(text.Text, qt.Equals, test.want)
			report, ok := result.StructuredContent.(SearchReport)
			c.Assert(ok, qt.IsTrue)
			c.Assert(report.Contexts, qt.DeepEquals, test.entries)
		})
	}
}

func TestDispatchedTool(t *testing.T) {
	c := qt.New(t)
	c.Check(dispatchedTool(&mcp.CallToolParamsRaw{Arguments: json.RawMessage(`{"contextId":"c","tool":"go_search","arguments":{}}`)}), qt.Equals, "go_search")
	c.Check(dispatchedTool(&mcp.CallToolParamsRaw{Arguments: json.RawMessage(`[]`)}), qt.Equals, "")
}
