//go:build !linux

package feasibility

import "os/exec"

// The opt-in experiment refuses non-Linux execution. These definitions let its
// portable framing tests compile in the normal native unit-test matrix.
func configureBackendProcess(_ *exec.Cmd) {}

func killBackendProcess(cmd *exec.Cmd) error { return cmd.Process.Kill() }
