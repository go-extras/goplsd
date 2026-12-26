package bridge

import "github.com/modelcontextprotocol/go-sdk/mcp"

// toolTitles has a title for people for each tool that only reads the code on
// this machine.
var toolTitles = map[string]string{
	queryTool:               "Ask about Go code",
	"go_call_hierarchy":     "Show callers and callees",
	"go_diagnostics":        "Check Go files for errors",
	"go_file_context":       "Show what a Go file uses",
	"go_package_api":        "Show the API of a Go package",
	"go_rename_symbol":      "Prepare the edits for a new name",
	"go_search":             "Search Go symbols",
	"go_symbol_references":  "Find all uses of a Go symbol",
	"go_symbol_source":      "Read Go declarations",
	"go_workspace":          "Describe the Go workspace",
	"goplsd_contexts":       "List the Go projects",
	"goplsd_dispatch":       "Ask about a project by its context",
	SearchTool:              "Search Go symbols in all projects",
	workspaceStatusToolName: "Show the state of the Go project",
}

// annotated says of the tools that they only read. They write no code and no
// settings of other programs. A call about another Go module can add it to the
// list of projects of goplsd itself, as the README of the plugin says. Clients
// use the hints to decide about a question to the user and about calls at the
// same time. An empty hint means that a tool can destroy something and talks to
// the outside.
func annotated(tools []*mcp.Tool) []*mcp.Tool {
	result := make([]*mcp.Tool, len(tools))
	for i, tool := range tools {
		result[i] = tool
		title, known := toolTitles[tool.Name]
		if !known {
			continue
		}
		described := *tool
		described.Title = title
		described.Annotations = &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}
		result[i] = &described
	}
	return result
}
