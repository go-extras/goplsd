//go:build !windows

package gocommandguard

import (
	"os"
	"path/filepath"
)

func privateTempDir() (string, error) {
	parent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "gpc-")
}
