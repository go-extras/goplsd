package supervisor

import (
	"context"
	"os"
	"strconv"
	"strings"
)

func sampleProcess(ctx context.Context, pid int) ProcessUsage {
	usage := ProcessUsage{}
	if ctx.Err() != nil {
		usage.Unavailable = "sampling_cancelled"
		return usage
	}
	path := "/proc/" + strconv.Itoa(pid)
	// #nosec G304 -- Reads a kernel counter for the current process or an owned child.
	data, err := os.ReadFile(path + "/statm")
	if err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 1 {
			pages, parseErr := strconv.ParseUint(fields[1], 10, 64)
			if parseErr == nil {
				// #nosec G115 -- The operating system page size is a positive, bounded integer.
				bytes := pages * uint64(os.Getpagesize())
				usage.RSSBytes = &bytes
			}
		}
	}
	entries, err := os.ReadDir(path + "/fd")
	if err == nil {
		count := len(entries)
		usage.OpenDescriptors = &count
	}
	if usage.RSSBytes == nil || usage.OpenDescriptors == nil {
		usage.Unavailable = "process_exited_or_counters_inaccessible"
	}
	return usage
}
