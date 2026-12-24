package workspace

import (
	"os"
	"path/filepath"
)

// VolumeOf returns the root of the volume with an existing directory. A volume
// that is mounted in a directory counts as a part of the one around it.
func VolumeOf(directory string) (string, error) {
	if _, err := os.Stat(directory); err != nil {
		return "", err
	}
	return filepath.VolumeName(directory) + string(filepath.Separator), nil
}
