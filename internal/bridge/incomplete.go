package bridge

import (
	"encoding/json"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// projectTools answer from all packages of a project. A package that did not
// load makes such an answer shorter without any other sign of it.
var projectTools = []string{
	"go_workspace", "go_search", "go_symbol_references", "go_references", "go_implementation",
	"go_call_hierarchy", "go_rename_symbol", "go_diagnostics", "go_vulncheck", "goplsd_references",
}

// Incomplete describes the packages that did not load, or returns nil.
func Incomplete(binding Binding) *contract.Incomplete {
	if partial, ok := binding.(interface{ Incomplete() *contract.Incomplete }); ok {
		return partial.Incomplete()
	}
	return nil
}

func dispatchedTool(params *mcp.CallToolParamsRaw) string {
	var arguments struct {
		Tool string `json:"tool"`
	}
	if json.Unmarshal(params.Arguments, &arguments) != nil {
		return ""
	}
	return arguments.Tool
}

// noteIncomplete puts a note before an answer from an incomplete project. The
// first answer explains the reasons. Later the note is one sentence, and only
// where the answer depends on all packages. Call forget if the client does not
// get the answer.
func (c *connection) noteIncomplete(result *mcp.CallToolResult, binding Binding, tool, contextID string) (forget func()) {
	forget = func() {}
	if result == nil || result.IsError || contextID == "" {
		return forget
	}
	gaps := Incomplete(binding)
	c.mu.Lock()
	last := c.explained[contextID]
	told := last == gaps
	if !told {
		if c.explained == nil {
			c.explained = make(map[string]*contract.Incomplete)
		}
		c.explained[contextID] = gaps
		forget = func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.explained[contextID] == gaps {
				c.explained[contextID] = last
			}
		}
	}
	c.mu.Unlock()
	var text string
	switch {
	case gaps == nil && last == nil, told && !slices.Contains(projectTools, tool):
		return forget
	case gaps == nil:
		text = "All packages of the project are loaded now."
	case told:
		text = gaps.Short()
	default:
		text = gaps.Explain()
	}
	result.Content = slices.Insert(result.Content, 0, mcp.Content(&mcp.TextContent{Text: text}))
	return forget
}
