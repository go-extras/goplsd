package hostusage

import (
	"encoding/binary"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The proc_info calls behind libproc, from <sys/proc_info.h> and
// <libproc.h>. The offsets are those of struct rusage_info_v4 in
// <sys/resource.h>, which are the same on arm64 and amd64.
const (
	callListPIDs  = 1
	callPIDInfo   = 2
	callPIDRusage = 9

	parentOnly      = 6
	maxPIDList      = 1 << 20
	listDescriptors = 1
	descriptorSize  = 8
	rusageV4        = 4
	rusageV4Size    = 296

	userTimeOffset      = 16
	systemTimeOffset    = 24
	footprintOffset     = 72
	peakFootprintOffset = 240
)

func procInfo(call, pid, flavor uintptr, buffer []byte, size int) (int, bool) {
	var address unsafe.Pointer
	if len(buffer) > 0 {
		// #nosec G103 -- the kernel fills the buffer, which outlives the call.
		address = unsafe.Pointer(&buffer[0])
	}
	count, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, call, pid, flavor, 0, uintptr(address), uintptr(size))
	return int(count), errno == 0
}

// hostTime converts Mach time units. They are nanoseconds on Intel and
// 125/3 nanoseconds on Apple silicon.
var hostTime = sync.OnceValues(func() (numerator, denominator uint64) {
	if frequency, err := unix.SysctlUint64("hw.tbfrequency"); err == nil && frequency > 0 {
		return 1e9, frequency
	}
	return 0, 0
})

func process(pid int) Process {
	result := Process{MemoryKind: MemoryFootprint, OpenFiles: descriptors(pid)}
	buffer := make([]byte, rusageV4Size)
	// This call takes no buffer size; the flavor fixes it.
	if _, ok := procInfo(callPIDRusage, uintptr(pid), rusageV4, buffer, 0); !ok {
		return result
	}
	read := func(offset int) uint64 { return binary.NativeEndian.Uint64(buffer[offset:]) }
	result.MemoryBytes = new(read(footprintOffset))
	result.PeakMemoryBytes = new(read(peakFootprintOffset))
	if numerator, denominator := hostTime(); denominator != 0 {
		ticks := read(userTimeOffset) + read(systemTimeOffset)
		// Split the division so that weeks of CPU time cannot overflow.
		seconds, rest := ticks/denominator, ticks%denominator
		result.CPUMillis = new(seconds*1000 + rest*numerator/denominator/1e6)
	}
	return result
}

func descriptors(pid int) *uint64 {
	// A call without a buffer returns a size with spare room for new files.
	size, ok := procInfo(callPIDInfo, uintptr(pid), listDescriptors, nil, 0)
	for range 3 {
		if !ok || size <= 0 {
			return nil
		}
		buffer := make([]byte, size+32*descriptorSize)
		var used int
		if used, ok = procInfo(callPIDInfo, uintptr(pid), listDescriptors, buffer, len(buffer)); ok && used < len(buffer) {
			// #nosec G115 -- a successful call returns no negative size.
			return new(uint64(used / descriptorSize))
		}
		size = 2 * len(buffer)
	}
	return nil
}

func childPIDs(parent int) ([]int, bool) {
	// A full buffer means that the kernel left out the rest.
	for size := 4 * 1024; size <= maxPIDList; size *= 4 {
		buffer := make([]byte, size)
		used, ok := procInfo(callListPIDs, parentOnly, uintptr(parent), buffer, size)
		if !ok {
			return nil, false
		}
		if used >= size {
			continue
		}
		var result []int
		for offset := 0; offset+4 <= used; offset += 4 {
			if pid := binary.NativeEndian.Uint32(buffer[offset:]); pid != 0 {
				result = append(result, int(pid))
			}
		}
		return result, true
	}
	return nil, false
}

func fileTable() (open, maximum *uint64) {
	if value, err := unix.SysctlUint32("kern.num_files"); err == nil {
		open = new(uint64(value))
	}
	if value, err := unix.SysctlUint32("kern.maxfiles"); err == nil {
		maximum = new(uint64(value))
	}
	return open, maximum
}
