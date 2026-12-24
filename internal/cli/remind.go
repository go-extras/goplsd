package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/reminder"
)

// runRemind is a hook of an agent. It must not exit with exitUsage: Claude
// Code would block the tool call.
func runRemind(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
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
	}); err != nil {
		return fail(stderr, err, exitFailure)
	}
	return exitOK
}
