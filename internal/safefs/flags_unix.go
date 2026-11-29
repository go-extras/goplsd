//go:build unix

package safefs

import (
	"os"
	"syscall"
)

const nonblockingReadFlag = syscall.O_NONBLOCK

func retainRoot(root *os.Root) (*os.Root, error) { return root, nil }
