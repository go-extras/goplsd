package service

import "os"

// openRunningExecutable opens the image the kernel runs. /proc/self/exe
// refers to it even after its path was replaced or removed.
func openRunningExecutable() (*os.File, error) {
	return os.Open("/proc/self/exe")
}
