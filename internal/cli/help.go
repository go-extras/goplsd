package cli

import (
	"flag"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/manager"
)

// commandHelp describes one command and names the flags that it uses. The
// commands share one flag set, which also accepts the flags of the others.
var commandHelp = map[string]struct {
	about string
	flags string
}{
	"serve": {
		"Run the private per-user foreground service until it is interrupted.",
		"go config-dir share-packages max-contexts max-initializing max-pending max-concurrent max-files max-inventory-bytes " +
			"initialization-timeout request-timeout idle-ttl recent-contexts recent-ttl poll-interval no-artifact-store experimental-artifact-store engine backend backend-manifest max-backends",
	},
	"mcp": {
		"Connect an MCP client over standard input and output. Agents usually start\ngoplsd mcp --auto-project --multi --resilient",
		"auto-project multi resilient prepare-public go root profile context editor-session indexed hybrid",
	},
	"lsp": {
		"Connect an LSP client over standard input and output.",
		"auto-project root profile context client-name",
	},
	"dashboard":       {"Show the state of the service as a live read-only web page.", "open include-paths"},
	"status":          {"Show the projects, contexts, limits and metrics of the service.", "offset limit json"},
	"doctor":          {"Diagnose a workspace without opening it.", "root profile context json"},
	"support":         {"Print a redacted JSON support bundle.", "include-paths offset limit"},
	"shutdown":        {"Drain and stop the foreground service.", "json"},
	"project.add":     {"Register a repository.", "root name discovery config json"},
	"project.list":    {"List the registered repositories.", "json"},
	"project.get":     {"Show one registration.", "id json"},
	"project.update":  {"Replace the configuration of a registration.", "id revision config root name discovery json"},
	"project.remove":  {"Remove a registration. The files stay.", "id revision json"},
	"project.refresh": {"Look for new and removed worktrees of a registration.", "id json"},
	"context.list":    {"List the workspaces that a client can select.", "json"},
	"context.close":   {"Close an open context.", "id json"},
	"context.refresh": {"Check the files of a context again.", "id json"},
	"editor.list":     {"List the editor sessions to which an agent can attach.", "json"},
	"backend.restart": {"Restart a backend.", "id json"},
	"backend.upgrade": {"Replace the private backend.", "backend backend-manifest json"},
}

// helpError carries the help of a command to the caller of parse.
type helpError string

func (helpError) Error() string { return flag.ErrHelp.Error() }

// groupHelp lists the subcommands of a command such as project.
func groupHelp(command string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Usage: goplsd %s <operation> [flags]\n\nOperations:\n", command)
	for _, operation := range slices.Sorted(maps.Keys(commandHelp)) {
		if name, ok := strings.CutPrefix(operation, command+"."); ok {
			fmt.Fprintf(&text, "  %-9s %s\n", name, commandHelp[operation].about)
		}
	}
	fmt.Fprintf(&text, "\ngoplsd %s <operation> --help lists the flags.\n", command)
	return text.String()
}

// flagHelp describes the flags of one command.
func flagHelp(operation string, flags *flag.FlagSet) string {
	help := commandHelp[operation]
	var text strings.Builder
	fmt.Fprintf(&text, "Usage: goplsd %s [flags]\n\n%s\n\nFlags:\n", strings.ReplaceAll(operation, ".", " "), help.about)
	for name := range strings.FieldsSeq(help.flags + " runtime-dir") {
		f := flags.Lookup(name)
		kind, about := flag.UnquoteUsage(f)
		if kind != "" {
			kind = " " + strings.ToUpper(kind)
		}
		fmt.Fprintf(&text, "  --%s%s\n        %s", f.Name, kind, about)
		value := f.DefValue
		if operation == "serve" {
			// parse raises these limits after it has read the flags.
			raised := 0
			switch name {
			case "max-contexts":
				raised = manager.SharedOptions().MaxContexts
			case "max-initializing":
				raised = manager.SharedOptions().MaxInitializations
			case "recent-contexts":
				raised = manager.SharedOptions().RecentContexts
			}
			if raised != 0 {
				value = fmt.Sprintf("%d, or %s without shared packages", raised, value)
			}
		}
		if value != "" && value != "false" && value != "0" {
			fmt.Fprintf(&text, " (default %s)", value)
		}
		text.WriteString("\n")
	}
	return text.String()
}
