//go:build unix

package workspace

import (
	"os"
	"path/filepath"
	"syscall"
)

// VolumeOf returns the highest directory around an existing one that is on the
// same file system. That of a volume that is not mounted anymore is different,
// even if the directory for the mount is still there. A bind mount of the same
// file system does not count as a volume.
func VolumeOf(directory string) (string, error) {
	device, err := deviceOf(directory)
	if err != nil {
		return "", err
	}
	for {
		parent := filepath.Dir(directory)
		if parent == directory {
			return directory, nil
		}
		above, err := deviceOf(parent)
		if err != nil {
			return "", err
		}
		if above != device {
			return directory, nil
		}
		directory = parent
	}
}

// deviceOf returns a value to compare. Its type depends on the system.
func deviceOf(path string) (any, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, syscall.ENOTSUP
	}
	return stat.Dev, nil
}
