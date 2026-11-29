package supervisor

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func listenerPending(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, syscall.ECONNREFUSED)
}
