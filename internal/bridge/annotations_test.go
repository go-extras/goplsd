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
	c.Assert(len(listed.Tools) > 10, qt.IsTrue)
	for _, tool := range append(listed.Tools, annotated([]*mcp.Tool{searchTool()})...) {
		data, err := json.Marshal(tool.Annotations)
		c.Assert(err, qt.IsNil)
		c.Check(tool.Title, qt.Not(qt.Equals), "", qt.Commentf(tool.Name))
		c.Check(string(data), qt.JSONEquals, map[string]any{
			"title": tool.Title, "readOnlyHint": true, "idempotentHint": true, "destructiveHint": false, "openWorldHint": false,
		}, qt.Commentf(tool.Name))
	}
}

func TestUnknownToolKeepsItsAnnotations(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	tool := &mcp.Tool{Name: "go_vulncheck", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	c.Assert(annotated([]*mcp.Tool{tool})[0], qt.Equals, tool)
}
