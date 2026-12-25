package bridge

import (
	"encoding/json"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A client can ask the user before each call of a tool that does not say that
// it only reads.
func TestToolsSayThatTheyOnlyRead(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	client, closeClient := partialClient(t, &testRouter{})
	defer closeClient()
	listed, err := client.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	seen := make(map[string]bool)
	for _, tool := range append(listed.Tools, annotated(append(nativeTools(), searchTool()))...) {
		if tool.Name == "go_native" || tool.Name == "go_vulncheck" {
			continue // a tool of the test, and one that goplsd neither lists nor runs
		}
		seen[tool.Name] = true
		data, err := json.Marshal(tool.Annotations)
		c.Assert(err, qt.IsNil)
		c.Check(tool.Title, qt.Not(qt.Equals), "", qt.Commentf(tool.Name))
		c.Check(string(data), qt.JSONEquals, map[string]any{
			"title": tool.Title, "readOnlyHint": true, "idempotentHint": true, "destructiveHint": false, "openWorldHint": false,
		}, qt.Commentf(tool.Name))
	}
	for name := range toolTitles {
		c.Check(seen[name], qt.IsTrue, qt.Commentf(name))
	}
}

func TestUnknownToolKeepsItsAnnotations(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	tool := &mcp.Tool{Name: "go_vulncheck", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	c.Assert(annotated([]*mcp.Tool{tool})[0], qt.Equals, tool)
}
