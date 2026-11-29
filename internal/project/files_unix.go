//go:build !windows

package project

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func platformSupported() bool { return true }

func mkdirPrivate(path string) error {
	// #nosec G703 -- The registry owner creates each validated absolute path component with owner-only access before publishing any state.
	return os.Mkdir(path, 0o700)
}
func privateDirectory(string) error    { return nil }
func privateOpenedFile(*os.File) error { return nil }
func materializeInfo(_ *os.Root, _ string, info fs.FileInfo) (fs.FileInfo, error) {
	return info, nil
}
func openFile(root *os.Root, name string, flags int) (*os.File, error) {
	return root.OpenFile(name, flags, 0o600)
}
func replaceState(root *os.Root, name string) error { return root.Rename(name, "registry.json") }

func privateInfo(info fs.FileInfo, directory bool) error {
	if info.Mode()&os.ModeSymlink != 0 || directory != info.IsDir() || !directory && !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("configuration path must be private and have the expected type")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	uid := os.Geteuid()
	if !ok || uid < 0 || int64(stat.Uid) != int64(uid) {
		return errors.New("configuration path belongs to another user")
	}
	return nil
}

func tryLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return err == nil, err
}

func unlock(file *os.File) error { return unix.Flock(int(file.Fd()), unix.LOCK_UN) }

func syncDirectory(root *os.Root) error {
	file, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
