package service

import (
	"context"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"time"
)

// Long-lived editor and MCP sessions can leave gigabytes of transient
// parsing and type-checking data behind. They never reach the idle release
// until their clients disconnect. Give unused pages back without dropping
// the package cache, changing the collector target or closing a session.
func trimSharedHeap(sharing bool) bool {
	_, gc := os.LookupEnv("GOGC")
	_, limit := os.LookupEnv("GOMEMLIMIT")
	return sharing && runtime.GOOS == "linux" && !gc && !limit
}

type heapUsage struct {
	allocated uint64 // cumulative allocations, including objects already freed
	free      uint64 // completely free spans still backed by physical memory
	objects   uint64 // live objects and objects not yet collected
	live      uint64 // estimate from the last collection
}

func (s *Service) watchHeap(ctx context.Context) {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/heap/live:bytes"},
	}
	reclaimBetweenBursts(ctx, func() heapUsage {
		metrics.Read(samples)
		return heapUsage{
			allocated: samples[0].Value.Uint64(), free: samples[1].Value.Uint64(),
			objects: samples[2].Value.Uint64(), live: samples[3].Value.Uint64(),
		}
	}, func() {
		s.mu.Lock()
		connected := len(s.connections) > 0 && !s.shutdownStarted && !s.upgrading
		s.mu.Unlock()
		if connected {
			debug.FreeOSMemory()
		}
	})
}

// Wait for two full seconds of low allocation activity. A growing live
// heap can look like garbage until the next collection, so bound the
// frequency even when the estimate was too high. Charge each half GiB
// of allocations to at most one attempt. Reuse the idle interval as a
// minimum delay between attempts, measured after reclamation finishes.
func reclaimBetweenBursts(ctx context.Context, sample func() heapUsage, reclaim func()) {
	const burst = 512 << 20
	const quietBytes = 8 << 20
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	var previous, baseline uint64
	var quiet int
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		h := sample()
		if h.allocated-previous <= quietBytes {
			quiet++
		} else {
			quiet = 0
		}
		previous = h.allocated
		if quiet >= 2 && h.allocated-baseline >= burst && h.free+h.objects >= h.live+burst &&
			time.Since(last) >= idleSampleInterval && ctx.Err() == nil {
			reclaim()
			last = time.Now()
			baseline = h.allocated
		}
		timer.Reset(time.Second)
	}
}
