package hostusage

import "golang.org/x/sys/unix"

// PhysicalMemory returns the size of the memory that this process can use, or
// zero if it is unknown.
func PhysicalMemory() uint64 {
	size, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return size
}
