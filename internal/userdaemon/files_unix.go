//go:build !windows

package userdaemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func currentOwner() (string, error) { return strconv.Itoa(os.Geteuid()), nil }

func prepareParent(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("service path must be clean and absolute")
	}
	current := string(filepath.Separator)
	for component := range strings.SplitSeq(strings.TrimPrefix(path, current), string(filepath.Separator)) {
		current = filepath.Join(current, component)
		// #nosec G703 -- Each parent component is checked before descending;
		// symlinks and foreign writable directories are rejected.
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			// #nosec G703 -- Missing owner-selected path components use 0700.
			if err := os.Mkdir(current, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			info, err = os.Lstat(current)
		}
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ok || (stat.Uid != 0 && int64(stat.Uid) != int64(os.Geteuid())) || info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("unsafe service directory %s", current)
		}
	}
	return nil
}

func checkFile(path string) error {
	if err := prepareParent(filepath.Dir(path)); err != nil {
		return err
	}
	// #nosec G703 -- Owner and type verification of the selected installation file.
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int64(stat.Uid) != int64(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return errors.New("installation file must be owner-only and regular")
	}
	return nil
}

func createPrivate(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func replaceFile(source, destination string) error {
	// #nosec G703 -- Callers validate ownership and expected contents before
	// replacing a known definition/state file from its private temporary sibling.
	return os.Rename(source, destination)
}
func executableMode(path string) error {
	// #nosec G302 G703 -- Owner execution on a new immutable binary; no other
	// account gains read, write, or execute permission.
	return os.Chmod(path, 0o700)
}
func syncParent(path string) error {
	// #nosec G304 G703 -- Flushes the already validated directory after rename.
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
