package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/reminder"
	"github.com/go-extras/goplsd/internal/service"
)

const remindHelp = `Usage: goplsd remind

Name the goplsd command for a shell search in Go files. This is a hook of an
agent: it reads a tool call as JSON from the standard input and adds a text to
it. It never blocks a call. The plugin for Claude Code and Codex sets it up.

If an agent or a subagent starts in a project with Go code, the text shows what
goplsd can do.

It also asks a running service to load the project with these files, so that the
first goplsd call does not wait for it.
`

// The command of the agent waits for the hook. A service that does not answer
// at once is busy, and the next command asks again.
const loadRequestTimeout = 500 * time.Millisecond

// runRemind is a hook of an agent. It must not exit with exitUsage: Claude
// Code would block the tool call.
func runRemind(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		return write(stdout, stderr, remindHelp)
	}
	if len(args) != 0 {
		return fail(stderr, errors.New("remind does not accept arguments; it reads a tool call of an agent from the standard input"), exitFailure)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return fail(stderr, err, exitFailure)
	}
	if err := reminder.Run(ctx, stdin, stdout, reminder.Session{
		Project: os.Getenv("CLAUDE_PROJECT_DIR"), Marks: filepath.Join(cache, "goplsd", "reminders"), Now: time.Now(),
		Environment: os.LookupEnv,
		Load: func(ctx context.Context, module string) bool {
			ctx, cancel := context.WithTimeout(ctx, loadRequestTimeout)
			defer cancel()
			request := service.Request{Version: service.ProtocolVersion, Operation: "project.load", Selection: bridge.Selection{Root: module}}
			// An older service does not know the request.
			response, err := control(ctx, filepath.Join(cache, "goplsd", "run"), request)
			return err == nil && response.Error == nil
		},
	}); err != nil {
		return fail(stderr, err, exitFailure)
	}
	return exitOK
}
