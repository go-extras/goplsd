package artifactstore

import (
	"syscall"

	"golang.org/x/sys/windows"
)

var platformStorageErrors = map[error]bool{
	windows.ERROR_DISK_FULL:           true,
	windows.ERROR_HANDLE_DISK_FULL:    true,
	windows.ERROR_DISK_QUOTA_EXCEEDED: true,
	windows.ERROR_ACCESS_DENIED:       false,
	windows.ERROR_SHARING_VIOLATION:   false,
	// Go defines ENOSPC on Windows, but Windows never returns it.
	syscall.ENOSPC: false,
}
