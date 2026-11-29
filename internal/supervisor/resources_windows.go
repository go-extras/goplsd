package supervisor

import (
	"context"
	"encoding/json"
	"os/exec"
	"strconv"
	"time"
)

func sampleProcess(parent context.Context, pid int) ProcessUsage {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	usage := ProcessUsage{}
	// #nosec G204 -- The static read-only script interpolates only an owned numeric PID.
	data, err := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Get-Process -Id "+strconv.Itoa(pid)+" -ErrorAction Stop | Select-Object WorkingSet64,HandleCount | ConvertTo-Json -Compress").Output()
	if err == nil {
		var counters struct {
			WorkingSet64 *uint64
			HandleCount  *int
		}
		if json.Unmarshal(data, &counters) == nil {
			usage.RSSBytes, usage.OpenHandles = counters.WorkingSet64, counters.HandleCount
		}
	}
	if usage.RSSBytes == nil || usage.OpenHandles == nil {
		usage.Unavailable = "process_exited_or_counters_inaccessible"
	}
	return usage
}
