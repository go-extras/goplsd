package hostusage

import "unsafe"

var globalMemoryStatus = kernel32.NewProc("GlobalMemoryStatusEx")

// memoryStatus is MEMORYSTATUSEX from <sysinfoapi.h>.
type memoryStatus struct {
	size, load                                   uint32
	physical, availablePhysical                  uint64
	pageFile, availablePageFile                  uint64
	virtual, availableVirtual, extendedAvailable uint64
}

// PhysicalMemory returns the size of the memory that this process can use, or
// zero if it is unknown.
func PhysicalMemory() uint64 {
	var status memoryStatus
	status.size = uint32(unsafe.Sizeof(status))
	// #nosec G103 -- the call fills status, which outlives it.
	ok, _, err := globalMemoryStatus.Call(uintptr(unsafe.Pointer(&status)))
	if !succeeded(ok, err) {
		return 0
	}
	return status.physical
}
