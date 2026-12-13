// Package gosdk resolves Go launchers and SDK roots for build profiles.
package gosdk

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// Executable resolves the target of an absolute Go launcher path.
func Executable(path string) (string, error) {
	return sdkTarget(path, false)
}

// Root resolves directory links in the reported GOROOT on Windows.
func Root(path string) (string, error) {
	return sdkTarget(path, true)
}

// Windows exposes directory junctions as irregular files to Lstat. Resolve
// the opened target instead of walking components with EvalSymlinks. Do this
// on each selection, before looking up cached profile evidence.
func sdkTarget(path string, directory bool) (_ string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return "", fs.ErrInvalid
	}
	// #nosec G304 G703 -- Query the identity of the selected Go launcher or its reported SDK.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fs.ErrInvalid
	}
	// Zero flags request a normalized path with a DOS volume name.
	var size uint32 = 512
	for {
		buffer := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], size, 0)
		if err != nil {
			return "", err
		}
		if n >= 32768 {
			return "", fs.ErrInvalid
		}
		if n >= size {
			size = n + 1
			continue
		}
		name := windows.UTF16ToString(buffer[:n])
		if unc, ok := strings.CutPrefix(name, "\\\\?\\UNC\\"); ok {
			name = "\\\\" + unc
		} else {
			name = strings.TrimPrefix(name, "\\\\?\\")
		}
		if !filepath.IsAbs(name) {
			return "", fs.ErrInvalid
		}
		target, err := os.Stat(name)
		if err != nil {
			return "", err
		}
		if !os.SameFile(opened, target) {
			return "", fs.ErrInvalid
		}
		return name, nil
	}
}
