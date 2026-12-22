package hostusage

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	getProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
	getHandleCount       = kernel32.NewProc("GetProcessHandleCount")
)

// memoryCounters is PROCESS_MEMORY_COUNTERS_EX from <psapi.h>.
type memoryCounters struct {
	size, pageFaults                                         uint32
	peakWorkingSet, workingSet                               uintptr
	peakPagedPool, pagedPool, peakNonPagedPool, nonPagedPool uintptr
	pagefile, peakPagefile, private                          uintptr
}

func current() Current { return Current{Process: sample(windows.CurrentProcess())} }

func process(pid int) Process {
	// #nosec G115 -- a process identifier is a DWORD.
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return Process{MemoryKind: MemoryPrivate}
	}
	result := sample(handle)
	// An exited process stays readable while any handle to it is open. Its
	// handle is signaled then. Only a running process has a usage.
	state, waitErr := windows.WaitForSingleObject(handle, 0)
	if err := windows.CloseHandle(handle); err != nil || waitErr != nil || state != uint32(windows.WAIT_TIMEOUT) {
		return Process{MemoryKind: MemoryPrivate}
	}
	return result
}

func sample(handle windows.Handle) Process {
	result := Process{MemoryKind: MemoryPrivate}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err == nil {
		result.CPUMillis = new((ticks(kernel) + ticks(user)) / 10000)
	}
	var memory memoryCounters
	memory.size = uint32(unsafe.Sizeof(memory))
	// #nosec G103 -- the call fills memory, which outlives it.
	ok, _, err := getProcessMemoryInfo.Call(uintptr(handle), uintptr(unsafe.Pointer(&memory)), uintptr(memory.size))
	if succeeded(ok, err) {
		result.MemoryBytes = new(uint64(memory.private))
		result.PeakMemoryBytes = new(uint64(memory.peakPagefile))
	}
	var handles uint32
	// #nosec G103 -- the call fills handles, which outlives it.
	ok, _, err = getHandleCount.Call(uintptr(handle), uintptr(unsafe.Pointer(&handles)))
	if succeeded(ok, err) {
		result.OpenFiles = new(uint64(handles))
	}
	return result
}

// succeeded reads the result of a call that returns zero on failure. The
// error is always set and means something only then.
func succeeded(result uintptr, err error) bool { return result != 0 || err == nil }

func ticks(value windows.Filetime) uint64 {
	return uint64(value.HighDateTime)<<32 | uint64(value.LowDateTime)
}

func childPIDs(int) ([]int, bool) { return nil, false }

func fileTable() (open, maximum *uint64) { return nil, nil }

func exited(int) bool { return true }
