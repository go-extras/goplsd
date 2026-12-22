//go:build linux || darwin

package hostusage

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const waitForPID = 1

// exited reports whether a child of this process has ended. It leaves the
// child for its owner to wait for and needs no descriptor.
func exited(pid int) bool {
	// siginfo_t has 128 bytes on Linux and 104 on macOS, and starts with the
	// signal number. That stays zero while the child runs.
	var info [32]int32
	for {
		// #nosec G103 -- the kernel fills the buffer, which outlives the call.
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, waitForPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, 0, 0)
		if errno != unix.EINTR {
			return errno == unix.ECHILD || errno == 0 && info[0] != 0
		}
	}
}

func cpuMillis(who int) *uint64 {
	var usage unix.Rusage
	if err := unix.Getrusage(who, &usage); err != nil {
		return nil
	}
	return new(uint64(max(0, (usage.Utime.Nano()+usage.Stime.Nano())/1e6)))
}

func current() Current {
	result := Current{Process: process(unix.Getpid()), FinishedChildrenCPUMillis: cpuMillis(unix.RUSAGE_CHILDREN)}
	result.CPUMillis = cpuMillis(unix.RUSAGE_SELF)
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err == nil && limit.Cur < 1<<62 {
		result.OpenFilesLimit = new(uint64(limit.Cur))
	}
	return result
}
