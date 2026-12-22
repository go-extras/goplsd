package supervisor

import (
	"cmp"
	"context"
	"os"
	"slices"
	"sort"

	"github.com/go-extras/goplsd/internal/hostusage"
)

// ProcessUsage is an observation, never an admission limit or process handle.
// Missing platform counters remain explicitly unavailable rather than zero.
type ProcessUsage struct {
	Epoch           uint64  `json:"epoch,omitempty"`
	RSSBytes        *uint64 `json:"rssBytes"`
	OpenDescriptors *int    `json:"openDescriptors"`
	OpenHandles     *int    `json:"openHandles"`
	Unavailable     string  `json:"unavailable,omitempty"`
}

// ResourceUsage samples only children still owned by this supervisor. Process
// identifiers are never returned or used to signal a process through this API.
func (p *Pool) ResourceUsage(ctx context.Context) []ProcessUsage {
	p.mu.Lock()
	type owned struct {
		pid   int
		epoch uint64
	}
	var children []owned
	for _, entry := range p.entries {
		if entry.process != nil && entry.process.cmd.Process != nil && !channelClosed(entry.process.done) {
			children = append(children, owned{pid: entry.process.cmd.Process.Pid, epoch: entry.process.epoch})
		}
	}
	p.mu.Unlock()
	result := make([]ProcessUsage, 0, len(children))
	for _, child := range children {
		usage := sampleProcess(ctx, child.pid)
		usage.Epoch = child.epoch
		result = append(result, usage)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Epoch < result[j].Epoch })
	return result
}

// BackendUsage is a live observation of one owned backend process.
type BackendUsage struct {
	Epoch uint64 `json:"epoch"`
	hostusage.Process
}

// LiveUsage samples the owned backends without starting a process, and sums
// the other running children of this process. The last result is false where
// the platform cannot list children.
func (p *Pool) LiveUsage() ([]BackendUsage, hostusage.Children, bool) {
	owned := make(map[int]bool)
	result := []BackendUsage{}
	p.mu.Lock()
	for _, entry := range p.entries {
		pid, epoch := entry.startingPID, entry.epoch
		if process := entry.process; process != nil {
			if process.cmd.Process == nil || channelClosed(process.done) {
				continue
			}
			pid, epoch = process.cmd.Process.Pid, process.epoch
		}
		if pid != 0 {
			owned[pid] = true
			result = append(result, BackendUsage{Epoch: epoch, Process: hostusage.Of(pid)})
		}
	}
	p.mu.Unlock()
	slices.SortFunc(result, func(a, b BackendUsage) int { return cmp.Compare(a.Epoch, b.Epoch) })
	helpers, ok := hostusage.RunningChildren(owned)
	return result, helpers, ok
}

// CurrentProcessUsage allows qualification to distinguish manager memory from
// the supervised native backends instead of presenting Go heap as total RSS.
func CurrentProcessUsage(ctx context.Context) ProcessUsage { return sampleProcess(ctx, os.Getpid()) }
