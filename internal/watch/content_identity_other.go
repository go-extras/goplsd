//go:build !linux && !darwin

package watch

import (
	"io/fs"
)

func contentReuseIdentity(string, fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	return [reuseIdentitySize]byte{}, false
}

func contentReuseFilesystem(string) bool {
	return false
}

func contentReuseDomain(string) (uint64, bool) {
	return 0, false
}
