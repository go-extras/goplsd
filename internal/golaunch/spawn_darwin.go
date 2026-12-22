package golaunch

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// The Go heap can occupy gigabytes before a second go list. Forking to
// exec the SDK shadows the heap on Darwin. The kernel can then ignore
// MADV_FREE_REUSABLE for released pages. Spawn the SDK directly instead.
//
// These are the public Darwin <spawn.h> signatures. The two opaque handles
// are void pointers, pid_t and int are 32-bit, and the flags are a short.
// Keep the dependency on these symbols optional, including on older hosts.
type libc struct {
	spawn                       func(*int32, string, *uintptr, *uintptr, **byte, **byte) int32
	initActions, destroyActions func(*uintptr) int32
	chdir                       func(*uintptr, string) int32
	dup                         func(*uintptr, int32, int32) int32
	initAttr, destroyAttr       func(*uintptr) int32
	setFlags                    func(*uintptr, int16) int32
	setGroup                    func(*uintptr, int32) int32
	setMask                     func(*uintptr, *uint32) int32
}

func bind(fn any, name string) bool {
	symbol, err := purego.Dlsym(purego.RTLD_DEFAULT, name)
	if err != nil {
		return false
	}
	purego.RegisterFunc(fn, symbol)
	return true
}

var system = sync.OnceValue(func() *libc {
	l := new(libc)
	if !bind(&l.spawn, "posix_spawn") ||
		!bind(&l.initActions, "posix_spawn_file_actions_init") ||
		!bind(&l.destroyActions, "posix_spawn_file_actions_destroy") ||
		(!bind(&l.chdir, "posix_spawn_file_actions_addchdir") && !bind(&l.chdir, "posix_spawn_file_actions_addchdir_np")) ||
		!bind(&l.dup, "posix_spawn_file_actions_adddup2") ||
		!bind(&l.initAttr, "posix_spawnattr_init") ||
		!bind(&l.destroyAttr, "posix_spawnattr_destroy") ||
		!bind(&l.setFlags, "posix_spawnattr_setflags") ||
		!bind(&l.setGroup, "posix_spawnattr_setpgroup") ||
		!bind(&l.setMask, "posix_spawnattr_setsigmask") {
		return nil
	}
	return l
})

func eligible(cmd *exec.Cmd) bool {
	return cmd.Err == nil && cmd.Process == nil && cmd.ProcessState == nil &&
		len(cmd.ExtraFiles) == 0 && cmd.Stdin == nil && len(cmd.Args) > 0 &&
		filepath.IsAbs(cmd.Path) && (cmd.Dir == "" || filepath.IsAbs(cmd.Dir)) &&
		(cmd.SysProcAttr == nil || *cmd.SysProcAttr == (syscall.SysProcAttr{Setpgid: true})) &&
		system() != nil
}

// C only borrows these vectors during posix_spawn. Pin both the pointer
// array and the strings for the duration of the call.
func vector(pin *runtime.Pinner, args []string) (**byte, error) {
	values, err := syscall.SlicePtrFromStrings(args)
	if err != nil {
		return nil, err
	}
	pin.Pin(&values[0])
	for _, p := range values[:len(values)-1] {
		pin.Pin(p)
	}
	return &values[0], nil
}

// spawnError converts the error number that the posix_spawn functions return.
func spawnError(code int32) error {
	return syscall.Errno(code) // #nosec G115 -- Error numbers are small and positive.
}

func (l *libc) start(cmd *exec.Cmd, files [3]*os.File) (*os.Process, error) {
	if strings.IndexByte(cmd.Dir, 0) >= 0 || strings.IndexByte(cmd.Path, 0) >= 0 {
		return nil, syscall.EINVAL
	}
	var pin runtime.Pinner
	defer pin.Unpin()
	argv, err := vector(&pin, cmd.Args)
	if err != nil {
		return nil, err
	}
	env := cmd.Environ()
	for _, s := range cmd.Env {
		if strings.IndexByte(s, 0) >= 0 {
			return nil, syscall.EINVAL
		}
	}
	envp, err := vector(&pin, env)
	if err != nil {
		return nil, err
	}
	var actions, attr uintptr
	if code := l.initActions(&actions); code != 0 {
		return nil, spawnError(code)
	}
	defer l.destroyActions(&actions)
	if code := l.initAttr(&attr); code != 0 {
		return nil, spawnError(code)
	}
	defer l.destroyAttr(&attr)
	if cmd.Dir != "" {
		if code := l.chdir(&actions, cmd.Dir); code != 0 {
			return nil, spawnError(code)
		}
	}
	defer runtime.KeepAlive(files)
	var copies []int
	defer func() {
		for _, fd := range copies {
			//nolint:errcheck // The child has its own copy of this descriptor.
			_ = unix.Close(fd)
		}
	}()
	for i, file := range files {
		fd := file.Fd()
		if fd > 1<<31-1 {
			return nil, syscall.EBADF
		}
		if fd < 3 {
			// A parent may have closed a standard stream. Keep dup2 sources
			// independent from all three destinations in the child.
			copyFD, err := unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 3)
			if err != nil {
				return nil, err
			}
			copies = append(copies, copyFD)
			fd = uintptr(copyFD) // #nosec G115 -- fcntl returned a valid descriptor.
		}
		if code := l.dup(&actions, int32(fd), int32(i)); code != 0 {
			return nil, spawnError(code)
		}
	}
	// POSIX_SPAWN_CLOEXEC_DEFAULT closes every unrelated descriptor, even
	// when another goroutine opens a file concurrently.
	const (
		setPGID      = 0x0002
		setSigMask   = 0x0008
		closeDefault = 0x4000
	)
	flags := int16(setSigMask | closeDefault)
	if cmd.SysProcAttr != nil {
		flags |= setPGID
		if code := l.setGroup(&attr, 0); code != 0 {
			return nil, spawnError(code)
		}
	}
	var mask uint32
	if code := l.setMask(&attr, &mask); code != 0 {
		return nil, spawnError(code)
	}
	if code := l.setFlags(&attr, flags); code != 0 {
		return nil, spawnError(code)
	}
	var pid int32
	if code := l.spawn(&pid, cmd.Path, &actions, &attr, argv, envp); code != 0 {
		return nil, &os.PathError{Op: "posix_spawn", Path: cmd.Path, Err: spawnError(code)}
	}
	if pid <= 0 {
		return nil, errors.New("posix_spawn returned an invalid PID")
	}
	p, err := os.FindProcess(int(pid))
	if err != nil {
		return nil, fmt.Errorf("obtaining the spawned Go process: %w", err)
	}
	return p, nil
}
