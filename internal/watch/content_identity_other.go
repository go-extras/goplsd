//go:build !linux && !darwin

package watch

import (
	"io/fs"
)

func contentReuseIdentity(string, fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	return [reuseIdentitySize]byte{}, false
}

func contentReuseDevice(fs.FileInfo) (uint64, bool) {
	return 0, false
}

func contentReuseFilesystem(string) bool {
	return false
}
