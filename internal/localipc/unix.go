//go:build linux || darwin

package localipc

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

func owner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Geteuid())
}

func trustedAncestor(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || int64(stat.Uid) == int64(os.Geteuid())) && (info.Mode().Perm()&0o022 == 0 || info.Mode()&os.ModeSticky != 0)
}

// Prepare refuses symlinks in every path component and unsafe writable parent
// directories. Ancestors must belong to this user or root. Trusted sticky OS
// temporary directories are allowed as ancestors; the
// selected runtime itself must be owned by this user with exact mode 0700.
func Prepare(dir string) error { return walk(dir, true) }

// Verify is Prepare for a directory that must exist already.
func Verify(dir string) error { return walk(dir, false) }

func walk(dir string, create bool) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == string(filepath.Separator) {
		return pathError(nil)
	}
	current := string(filepath.Separator)
	for part := range strings.SplitSeq(strings.TrimPrefix(dir, string(filepath.Separator)), string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if create && errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(current, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return pathError(err)
			}
			info, err = os.Lstat(current)
		}
		if err != nil {
			return pathError(err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return pathError(nil)
		}
		if current == dir {
			if !owner(info) || info.Mode().Perm() != 0o700 {
				return pathError(nil)
			}
		} else if !trustedAncestor(info) {
			return pathError(nil)
		}
	}
	return nil
}

type LockFile struct{ file *os.File }

// TempDirSuffixMax is the longest name TempDir appends to its prefix:
// os.MkdirTemp appends a decimal uint32.
const TempDirSuffixMax = 10

// TempDir creates an owner-only child of an already validated runtime root.
func TempDir(parent, prefix string) (string, error) {
	if err := Prepare(parent); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, prefix)
}

// Lock obtains a nonblocking OS lock. Its inode remains in place after close:
// unlinking lock files would let concurrent contenders lock different inodes.
func Lock(dir, name string) (*LockFile, error) {
	path, err := endpointPath(dir, name)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, pathError(err)
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !owner(info) || info.Mode().Perm() != 0o600 {
		return nil, pathError(errors.Join(err, file.Close()))
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, contract.NewError(contract.CodeNotReady, contract.Identity{}, errors.Join(err, file.Close()))
	}
	return &LockFile{file: file}, nil
}

func (l *LockFile) Close() error {
	// An unrelated fork can hold a copy of the descriptor until exec.
	// Release the lock explicitly so it stops protecting the directory as
	// soon as its owner closes, even while that copy is still open.
	raw, err := l.file.SyscallConn()
	if err != nil {
		return errors.Join(err, l.file.Close())
	}
	var unlockErr error
	err = raw.Control(func(fd uintptr) {
		unlockErr = unix.Flock(int(fd), unix.LOCK_UN)
	})
	return errors.Join(err, unlockErr, l.file.Close())
}

func checkSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return pathError(err)
	}
	if info.Mode()&os.ModeSocket == 0 || !owner(info) || info.Mode().Perm()&0o077 != 0 {
		return pathError(nil)
	}
	return nil
}

// SecureFile protects a freshly created credential in an already private
// runtime directory, then verifies its owner and file type.
func SecureFile(path string) error {
	if err := Prepare(filepath.Dir(path)); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return pathError(err)
	}
	if !info.Mode().IsRegular() || !owner(info) {
		return pathError(nil)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return pathError(err)
	}
	return nil
}

// SecureSocket tightens a newly created backend listener before dial admission.
func SecureSocket(path string) error {
	if err := Prepare(filepath.Dir(path)); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return pathError(err)
	}
	if info.Mode()&os.ModeSocket == 0 || !owner(info) {
		return pathError(nil)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return pathError(err)
	}
	return checkSocket(path)
}

func Listen(dir, name string) (*Listener, error) {
	path, err := endpointPath(dir, name)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); err == nil {
		if err := checkSocket(path); err != nil {
			return nil, err
		}
		conn, dialErr := net.DialTimeout("unix", path, 100*time.Millisecond)
		if dialErr == nil {
			return nil, contract.NewError(contract.CodeNotReady, contract.Identity{}, conn.Close())
		}
		// Only ECONNREFUSED proves this verified socket has no listener. Timeout,
		// permission and resource failures must never justify unlinking it.
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, pathError(dialErr)
		}
		if err := os.Remove(path); err != nil {
			return nil, pathError(err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, pathError(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, pathError(errors.Join(err, listener.Close(), os.Remove(path)))
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, pathError(errors.Join(err, listener.Close()))
	}
	return &Listener{Listener: listener, path: path, file: info}, nil
}
