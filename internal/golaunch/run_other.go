//go:build !darwin

package golaunch

import (
	"context"
	"os/exec"
)

func run(_ context.Context, cmd *exec.Cmd) error { return cmd.Run() }

// Output collects standard output from a new SDK command.
func Output(_ context.Context, cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }
