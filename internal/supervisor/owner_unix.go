//go:build !windows

package supervisor

import (
	"os"
	"os/exec"
)

func configureOwnerPipe(cmd *exec.Cmd, reader *os.File) (string, error) {
	cmd.ExtraFiles = []*os.File{reader}
	return "3", nil
}
