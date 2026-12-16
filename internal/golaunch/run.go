// Package golaunch runs SDK queries with closed stdin. On macOS, starting
// a query should not leave a copy-on-write shadow of a large analysis heap.
package golaunch

import (
	"context"
	"os/exec"
)

// Run runs a new exec.CommandContext created with ctx and the default
// cancellation policy. The caller owns any *os.File it supplies for output.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	return run(ctx, cmd)
}
