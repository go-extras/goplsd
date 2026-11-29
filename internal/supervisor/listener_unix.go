//go:build !windows

package supervisor

import (
	"errors"
	"syscall"
)

func listenerPending(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }
