//go:build !linux && !darwin && !windows

package service

import (
	"fmt"
	"os"
	"runtime"
)

// openRunningExecutable refuses where the service cannot tell whether the
// file at the executable's path is still the running program.
func openRunningExecutable() (*os.File, error) {
	return nil, fmt.Errorf("%w on %s", errUnidentifiedExecutable, runtime.GOOS)
}
