// Package cli owns command dispatch and process-level output conventions.
package cli

import (
	"fmt"
	"io"

	"github.com/go-extras/goplsd/internal/version"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usage = `Usage: goplsd <command>

Available commands:
  help       Show this help
  version    Show application and build identity

Planned commands (not implemented):
  serve      Run the per-user service
  project    Manage registered projects
  mcp        Attach an MCP client
  lsp        Forward an editor LSP connection
  status     Inspect running contexts
  doctor     Diagnose configuration and environment

This build contains the development foundation only.
Roadmap: https://github.com/go-extras/goplsd/issues/1
`

// Run executes one CLI invocation. Protocol commands never print help to stdout
// when they fail. It does not read configuration or start background processes.
func Run(args []string, stdout, stderr io.Writer, build version.Info) int {
	output, err := commandOutput(args, build)
	if err != nil {
		return fail(stderr, err, exitUsage)
	}

	if _, err := io.WriteString(stdout, output); err != nil {
		return fail(stderr, fmt.Errorf("write output: %w", err), exitFailure)
	}

	return exitOK
}

func commandOutput(args []string, build version.Info) (string, error) {
	if len(args) == 0 {
		return usage, nil
	}

	command := args[0]
	switch command {
	case "help", "-h", "--help", "version", "--version":
		if len(args) != 1 {
			return "", fmt.Errorf("command %q does not accept arguments", command)
		}
		if command == "version" || command == "--version" {
			return build.String() + "\n", nil
		}
		return usage, nil
	case "serve", "project", "mcp", "lsp", "status", "doctor":
		return "", fmt.Errorf("command %q is not implemented; see the project roadmap", command)
	default:
		return "", fmt.Errorf("unknown command %q; run goplsd --help", command)
	}
}

func fail(stderr io.Writer, err error, code int) int {
	if _, writeErr := fmt.Fprintf(stderr, "goplsd: %v\n", err); writeErr != nil {
		return exitFailure
	}
	return code
}
