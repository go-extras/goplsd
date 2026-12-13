//go:build !windows

package workspace

import "path/filepath"

func resolveGoExecutable(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

func resolveSDKRoot(path string) (string, error) {
	return path, nil
}
