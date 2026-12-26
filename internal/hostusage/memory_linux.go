package hostusage

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// PhysicalMemory returns the size of the memory that this process can use, or
// zero if it is unknown. A container can have less than the host.
func PhysicalMemory() uint64 {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0
	}
	return memoryLimit(uint64(info.Totalram)*uint64(info.Unit), "/sys/fs/cgroup/memory.max")
}

func memoryLimit(total uint64, path string) uint64 {
	data, err := os.ReadFile(path) // #nosec G304 -- a fixed kernel file.
	if err != nil {
		return total
	}
	limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || limit == 0 {
		return total // "max" is no limit.
	}
	return min(total, limit)
}
