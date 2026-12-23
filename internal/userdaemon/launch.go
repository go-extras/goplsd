package userdaemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
)

const launchOperation = "launch"

// Launch runs a command until it ends and returns its exit code. launchd uses
// it to start the active version. Updates do not replace the launcher, so it
// must not depend on anything that a later version can change.
//
// A signal that ends the context goes on to the command, which then has the
// time that the service manager gives. If the launcher dies, launchd ends the
// command, because both are in one process group.
func Launch(ctx context.Context, command []string, stdout, stderr io.Writer) (int, error) {
	if runtime.GOOS == "windows" {
		return 0, errors.New("daemon launch is for launchd")
	}
	if len(command) == 0 || !filepath.IsAbs(command[0]) {
		return 0, errors.New("daemon launch needs the absolute path of a program")
	}
	// #nosec G204 G702 -- The service definition names an installed version. The
	// program gets no rights that the caller does not have.
	process := exec.CommandContext(ctx, command[0], command[1:]...)
	process.Stdout, process.Stderr = stdout, stderr
	process.Cancel = func() error { return process.Process.Signal(syscall.SIGTERM) }
	if err := process.Start(); err != nil {
		return 0, err
	}
	debug.FreeOSMemory() // The launcher only waits from now on.
	err := process.Wait()
	if process.ProcessState == nil {
		return 0, err
	}
	if code := process.ProcessState.ExitCode(); code >= 0 {
		return code, nil
	}
	return 0, fmt.Errorf("the service ended: %s", process.ProcessState)
}
