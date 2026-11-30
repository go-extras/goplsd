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

type contentReuseDomains struct{}

func newContentReuseDomains() contentReuseDomains {
	return contentReuseDomains{}
}

func (contentReuseDomains) lookup(string) (uint64, bool) {
	return 0, false
}
