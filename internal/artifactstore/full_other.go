//go:build !windows

package artifactstore

import "syscall"

// fullFileSystem lists the errors a file operation returns when the file
// system or the user's quota has no room.
var fullFileSystem = []error{syscall.ENOSPC, syscall.EDQUOT}

func classifyStoreOpenError(_ string, err error) error { return err }
