//go:build windows

package localipc

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/ownerfs"
)

// Prepare creates missing directories with a protected owner-only DACL. It
// rejects symlinks, junctions, remote UNC paths and untrusted existing leaves.
func Prepare(directory string) error { return walk(directory, true) }

// verify is Prepare for a directory that must exist already.
func verify(directory string) error { return walk(directory, false) }

func walk(directory string, create bool) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || strings.HasPrefix(directory, `\\`) {
		return pathError(nil)
	}
	volume := filepath.VolumeName(directory)
	if len(volume) != 2 || directory == volume+string(filepath.Separator) {
		return pathError(nil)
	}
	current := volume + string(filepath.Separator)
	for part := range strings.SplitSeq(strings.TrimPrefix(directory, current), string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if create && errors.Is(err, os.ErrNotExist) {
			if err := ownerfs.Mkdir(current); err != nil && !errors.Is(err, os.ErrExist) {
				return pathError(err)
			}
			info, err = os.Lstat(current)
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return pathError(err)
		}
		// The native descriptor check rejects all reparse directory kinds,
		// including junctions that os.FileMode may not describe as symlinks.
		if current == directory {
			if err := ownerfs.Check(current, ownerfs.Directory); err != nil {
				return pathError(err)
			}
		} else if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return pathError(nil)
		}
	}
	return nil
}

// TempDirSuffixMax is the length of the random name TempDir appends to its
// prefix.
const TempDirSuffixMax = 16

// TempDir creates an explicitly owned private child even when the process's
// default Windows token owner is the Administrators group.
func TempDir(parent, prefix string) (string, error) {
	if strings.ContainsAny(prefix, "/\\\x00") || len(prefix) > 32 {
		return "", pathError(nil)
	}
	if err := Prepare(parent); err != nil {
		return "", err
	}
	for range 32 {
		path := filepath.Join(parent, prefix+rand.Text()[:16])
		if err := ownerfs.Mkdir(path); errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return "", pathError(err)
		}
		return path, nil
	}
	return "", contract.NewError(contract.CodeResourceExhausted, contract.Identity{}, nil)
}

type LockFile struct{ file *os.File }

// Lock coordinates independent processes without deleting the lock's identity.
func Lock(directory, name string) (*LockFile, error) {
	path, err := endpointPath(directory, name)
	if err != nil {
		return nil, err
	}
	file, err := ownerfs.Open(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, pathError(err)
	}
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{}); err != nil {
		return nil, contract.NewError(contract.CodeNotReady, contract.Identity{}, errors.Join(err, file.Close()))
	}
	return &LockFile{file: file}, nil
}

func (l *LockFile) Close() error { return l.file.Close() }

func checkSocket(path string) error {
	if err := ownerfs.Check(path, ownerfs.Socket); err != nil {
		return pathError(err)
	}
	return nil
}

// SecureFile and SecureSocket only accept fresh children that already inherit
// owner-only access from a verified private parent directory.
func SecureFile(path string) error {
	if err := ownerfs.Secure(path, ownerfs.File); err != nil {
		return pathError(err)
	}
	return nil
}

func SecureSocket(path string) error {
	if err := ownerfs.Secure(path, ownerfs.Socket); err != nil {
		return pathError(err)
	}
	return nil
}

func Listen(directory, name string) (*Listener, error) {
	path, err := endpointPath(directory, name)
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
		if !errors.Is(dialErr, windows.WSAECONNREFUSED) {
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
	if err := SecureSocket(path); err != nil {
		return nil, errors.Join(err, listener.Close(), os.Remove(path))
	}
	info, err := ownerfs.Stat(path, ownerfs.Socket)
	if err != nil {
		return nil, errors.Join(pathError(err), listener.Close())
	}
	return &Listener{Listener: listener, path: path, file: info}, nil
}

func checkPeer(conn net.Conn) error {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return pathError(nil)
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return pathError(err)
	}
	var pid, returned uint32
	var ioctlError error
	err = raw.Control(func(handle uintptr) {
		// SIO_AF_UNIX_GETPEERPID from afunix.h, _WSAIOR(IOC_VENDOR, 256).
		const getPeerPID = windows.IOC_OUT | windows.IOC_VENDOR | 256
		// #nosec G103 -- The synchronous ioctl receives the exact size of the live DWORD buffer; no pointer is retained and the PID is validated before its owner is queried.
		ioctlError = windows.WSAIoctl(windows.Handle(handle), getPeerPID, nil, 0, (*byte)(unsafe.Pointer(&pid)), uint32(unsafe.Sizeof(pid)), &returned, nil, 0)
	})
	if err != nil {
		return pathError(fmt.Errorf("control AF_UNIX peer socket: %w", err))
	}
	if err := checkPeerProcess(pid, returned, ioctlError); err != nil {
		return pathError(err)
	}
	return nil
}

func checkPeerProcess(pid, returned uint32, ioctlError error) error {
	if ioctlError != nil {
		return fmt.Errorf("get AF_UNIX peer process: %w", ioctlError)
	}
	// Windows AF_UNIX can fill the DWORD PID while leaving lpBytesReturned at
	// zero. Only synchronous success and a nonzero PID are eligible for the
	// mandatory token-owner check; other output lengths remain invalid.
	if pid == 0 || returned != 0 && returned != uint32(unsafe.Sizeof(pid)) {
		return fmt.Errorf("invalid AF_UNIX peer result (PID present: %t, output bytes: %d): %w", pid != 0, returned, os.ErrPermission)
	}
	if err := checkProcessOwner(pid); err != nil {
		return fmt.Errorf("verify AF_UNIX peer process owner: %w", err)
	}
	return nil
}

func checkProcessOwner(pid uint32) (err error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, windows.CloseHandle(process)) }()
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, token.Close()) }()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	sid, err := ownerfs.CurrentSID()
	if err != nil {
		return err
	}
	if !user.User.Sid.Equals(sid) {
		return os.ErrPermission
	}
	return nil
}
