package bridge

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/workspace"
)

// maxListedModules bounds the modules of a checkout without one in its root.
const maxListedModules = 10

// Project is a registered project with the contexts of its own directory.
type Project struct {
	Root      string
	Worktrees int // other Git worktrees that goplsd serves too
	Contexts  []Choice
}

// ProjectRouter lists the projects without a lookup in each worktree.
type ProjectRouter interface {
	Projects(ctx context.Context) ([]Project, error)
}

// projectList tells an agent about other projects. An absolute path is enough
// for the Go tools, so the list does not repeat every worktree.
func (c *connection) projectList(ctx context.Context, path string) (*mcp.CallToolResult, error) {
	var projects []Project
	var text strings.Builder
	router, ok := c.router.(ProjectRouter)
	if path == "" && ok {
		found, err := router.Projects(ctx)
		if err != nil {
			return nil, err
		}
		projects = found
		if len(projects) == 0 {
			text.WriteString("No Go project is registered. Start a session in a project, or register one with `goplsd project add --root DIRECTORY`.")
		}
	} else {
		choices, err := c.router.Choices(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, choice := range working(choices) {
			if len(projects) == 0 || projects[len(projects)-1].Root != choice.Root {
				projects = append(projects, Project{Root: choice.Root})
			}
			last := &projects[len(projects)-1]
			last.Contexts = append(last.Contexts, choice)
		}
	}
	if len(projects) != 0 {
		text.WriteString("The go_* tools answer for each project below and for its Git worktrees. Pass the absolute path of a file there, or set dir. Only goplsd_dispatch and goplsd_search need a context ID.\n")
	}
	for _, p := range projects {
		text.WriteString("\n" + p.Root)
		switch p.Worktrees {
		case 0:
		case 1:
			text.WriteString(" and 1 worktree")
		default:
			fmt.Fprintf(&text, " and %d worktrees", p.Worktrees)
		}
		for i, choice := range p.Contexts {
			text.WriteString([]string{": ", ", "}[min(i, 1)])
			if len(p.Contexts) > 1 {
				text.WriteString(choice.Profile + " ")
			}
			text.WriteString(choice.ContextID)
		}
		if len(p.Contexts) == 0 && workspace.ModuleOf(p.Root) == "" {
			modules, _ := workspace.Modules(ctx, p.Root)
			for _, module := range modules[:min(len(modules), maxListedModules)] {
				text.WriteString("\n\t" + module)
			}
			if len(modules) > maxListedModules {
				fmt.Fprintf(&text, "\n\t... and %d more", len(modules)-maxListedModules)
			}
		}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text.String()}}}, nil
}
