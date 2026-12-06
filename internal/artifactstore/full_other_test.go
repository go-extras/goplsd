//go:build !windows

package artifactstore

import "syscall"

var platformStorageErrors = map[error]bool{
	syscall.ENOSPC: true,
	syscall.EDQUOT: true,
	syscall.EACCES: false,
	syscall.EIO:    false,
}
