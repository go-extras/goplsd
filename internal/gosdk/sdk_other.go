//go:build !windows

// Package gosdk resolves Go launchers and SDK roots for build profiles.
package gosdk

import "path/filepath"

// Executable resolves the target of an absolute Go launcher path.
func Executable(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

// Root resolves directory links in the reported GOROOT on Windows.
func Root(path string) (string, error) {
	return path, nil
}
