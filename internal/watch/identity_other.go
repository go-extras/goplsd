//go:build !linux && !darwin && !windows

package watch

import (
	"io/fs"
	"os"
)

// Keep the package buildable without pretending that an unqualified platform
// provides the stable incarnation evidence required by polling freshness.
func directoryIdentity(*os.Root, fs.FileInfo) (string, error) {
	return "", fs.ErrInvalid
}
