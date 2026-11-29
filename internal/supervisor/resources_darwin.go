package supervisor

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func sampleProcess(parent context.Context, pid int) ProcessUsage {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	usage := ProcessUsage{}
	// #nosec G204 -- Fixed OS inspection command receives only an owned numeric PID.
	data, err := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(pid), "-o", "rss=").Output()
	if err == nil {
		kb, parseErr := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		if parseErr == nil {
			bytes := kb * 1024
			usage.RSSBytes = &bytes
		}
	}
	// #nosec G204 -- Fixed OS inspection command reads descriptors of the owned process.
	data, err = exec.CommandContext(ctx, "/usr/sbin/lsof", "-a", "-p", strconv.Itoa(pid), "-Ff").Output()
	if err == nil {
		count := 0
		for line := range strings.SplitSeq(string(data), "\n") {
			if field, ok := strings.CutPrefix(line, "f"); ok {
				if _, err := strconv.Atoi(field); err == nil {
					count++
				}
			}
		}
		usage.OpenDescriptors = &count
	}
	if usage.RSSBytes == nil || usage.OpenDescriptors == nil {
		usage.Unavailable = "process_exited_or_counters_inaccessible"
	}
	return usage
}
