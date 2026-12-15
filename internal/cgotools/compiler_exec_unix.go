//go:build unix

package cgotools

import (
	"slices"
	"syscall"
)

// passthrough replaces the adapter with the real compiler when there is
// nothing to observe. The build retains the compiler's PID and signal behavior.
func passthrough(command, args, environment []string) error {
	argv := append(slices.Clone(command), args...)
	// #nosec G204 G702 -- forward the exact invocation supplied by Go using the profile's selected compiler.
	return syscall.Exec(command[0], argv, environment)
}
