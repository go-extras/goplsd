//go:build !linux && !darwin && !windows

package supervisor

import "context"

func sampleProcess(context.Context, int) ProcessUsage {
	return ProcessUsage{Unavailable: "platform_counters_not_supported"}
}
