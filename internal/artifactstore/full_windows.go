package artifactstore

import "golang.org/x/sys/windows"

// fullFileSystem lists the errors a file operation returns when the volume
// or the user's quota has no room. Windows reports these codes, not the
// ENOSPC that Go defines for portability, and errors.Is does not map one
// to the other.
var fullFileSystem = []error{
	windows.ERROR_DISK_FULL,
	windows.ERROR_HANDLE_DISK_FULL,
	windows.ERROR_DISK_QUOTA_EXCEEDED,
}
