// Package hostusage reads process and system resource counters from the
// kernel. It starts no process, so a live view can sample it every second.
package hostusage

import (
	"os"
	"runtime"
)

// Memory kinds name what MemoryBytes counts. Values of different kinds are
// not comparable.
const (
	// MemoryFootprint is the physical footprint that macOS charges to the process.
	MemoryFootprint = "footprint"
	// MemoryResident is the resident set, which includes shared file pages.
	MemoryResident = "resident"
	// MemoryPrivate is the committed private memory of a Windows process.
	MemoryPrivate = "private"
)

// Process is one observation of a process. A nil counter was not available;
// it never means zero.
type Process struct {
	// CPUMillis is the user and system time since the process started.
	CPUMillis *uint64 `json:"cpuMillis"`
	// MemoryKind says what the two memory counters measure.
	MemoryKind      string  `json:"memoryKind,omitempty"`
	MemoryBytes     *uint64 `json:"memoryBytes"`
	PeakMemoryBytes *uint64 `json:"peakMemoryBytes"`
	// OpenFiles counts descriptors, or handles of every type on Windows.
	OpenFiles *uint64 `json:"openFiles"`
}

// Current adds the counters that only the calling process can read about
// itself.
type Current struct {
	Process
	// OpenFilesLimit is the soft descriptor limit. Windows has none.
	OpenFilesLimit *uint64 `json:"openFilesLimit"`
	// FinishedChildrenCPUMillis is the time of children that have exited
	// and been waited for, with their own waited-for descendants.
	FinishedChildrenCPUMillis *uint64 `json:"finishedChildrenCpuMillis"`
}

// Children sums the direct children that are running now. Counters that one
// of them could not report leave the sum short, so Unread counts those.
type Children struct {
	Running     int    `json:"running"`
	Unread      int    `json:"unread,omitempty"`
	MemoryBytes uint64 `json:"memoryBytes"`
	OpenFiles   uint64 `json:"openFiles"`
}

// System holds host-wide counters.
type System struct {
	OS   string `json:"os"`
	CPUs int    `json:"cpus"`
	// OpenFiles and MaxFiles describe the kernel's file table, which every
	// process on the host shares.
	OpenFiles *uint64 `json:"openFiles"`
	MaxFiles  *uint64 `json:"maxFiles"`
}

// Self samples the calling process.
func Self() Current { return current() }

// Of samples another process that the caller owns.
func Of(pid int) Process { return process(pid) }

// RunningChildren sums the direct children of the calling process, except
// those in skip. The second result is false where the platform has no cheap
// way to list them.
func RunningChildren(skip map[int]bool) (Children, bool) {
	pids, ok := childPIDs(os.Getpid())
	if !ok {
		return Children{}, false
	}
	var total Children
	for _, pid := range pids {
		if skip[pid] {
			continue
		}
		usage := process(pid)
		// The child can exit between the listing and its sample. A service
		// that is out of descriptors cannot read a running child either.
		if usage.MemoryBytes == nil && usage.OpenFiles == nil && exited(pid) {
			continue
		}
		total.Running++
		if usage.MemoryBytes == nil || usage.OpenFiles == nil {
			total.Unread++
		}
		if usage.MemoryBytes != nil {
			total.MemoryBytes += *usage.MemoryBytes
		}
		if usage.OpenFiles != nil {
			total.OpenFiles += *usage.OpenFiles
		}
	}
	return total, true
}

// Host samples host-wide counters.
func Host() System {
	result := System{OS: runtime.GOOS, CPUs: runtime.NumCPU()}
	result.OpenFiles, result.MaxFiles = fileTable()
	return result
}
