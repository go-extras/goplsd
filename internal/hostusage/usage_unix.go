//go:build linux || darwin

package hostusage

import "golang.org/x/sys/unix"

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
