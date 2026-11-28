package feasibility

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureBackendProcess(cmd *exec.Cmd) {
	// The isolated process group also owns Go command children. A failed fixture
	// may kill this group without touching another user's backend or processes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killBackendProcess(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
