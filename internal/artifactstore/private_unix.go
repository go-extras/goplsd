//go:build !windows

package artifactstore

import (
	"errors"
	"os"
	"syscall"
)

func ownedPrivately(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Geteuid()) && info.Mode().Perm()&0o077 == 0
}

func checkPrivateDirectory(dir string) error {
	info, err := os.Lstat(dir) // #nosec G703 -- the owner selects the store directory, which is checked here.
	if err != nil {
		return err
	}
	if !info.IsDir() || !ownedPrivately(info) {
		return errNotPrivate
	}
	return nil
}

// openPrivateFile creates the file for the owner alone, or opens an existing
// one that is still private.
func openPrivateFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 G703 -- the store names files in its checked private directory.
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || !ownedPrivately(info)) {
		err = errNotPrivate
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
