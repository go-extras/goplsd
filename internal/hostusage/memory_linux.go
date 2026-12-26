package hostusage

import (
	"os"
	"path"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// PhysicalMemory returns the size of the memory that this process can use, or
// zero if it is unknown. A control group, such as that of a container, can have
// less than the host.
func PhysicalMemory() uint64 {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0
	}
	total := uint64(info.Totalram) * uint64(info.Unit)
	groups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return total
	}
	return memoryLimit(total, string(groups), "/sys/fs/cgroup")
}

// memoryLimit returns the smallest limit of the control groups of a process and
// of their parents. The lines of /proc/self/cgroup are "0::PATH" for version 2
// and "NUMBER:CONTROLLERS:PATH" for version 1. In a container, the path can be
// that of the host. Only the root of the mounted tree is readable then, which is
// the group of the container.
func memoryLimit(total uint64, groups, mount string) uint64 {
	for line := range strings.Lines(groups) {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		tree, file := "", ""
		switch {
		case fields[0] == "0" && fields[1] == "":
			tree, file = mount, "memory.max"
		case strings.Contains(","+fields[1]+",", ",memory,"):
			tree, file = path.Join(mount, "memory"), "memory.limit_in_bytes"
		default:
			continue
		}
		for group := path.Clean("/" + fields[2]); ; group = path.Dir(group) {
			data, err := os.ReadFile(path.Join(tree, group, file)) // #nosec G304 -- a file of the kernel.
			if err == nil {
				limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
				if err == nil && limit != 0 { // "max" is no limit.
					total = min(total, limit)
				}
			}
			if group == "/" {
				break
			}
		}
	}
	return total
}
