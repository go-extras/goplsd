//go:build darwin || linux

package watch

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

func bulkFileMode(mode fs.FileMode) uint32 {
	permissions := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		permissions |= unix.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		permissions |= unix.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		permissions |= unix.S_ISVTX
	}
	return permissions
}
