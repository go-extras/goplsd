package watch

import (
	"context"
	"sync"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
)

// Each multi-root scan pins a set of directories until its final path checks.
// Budget these handles across editors. Allow three quarters of the soft
// limit for recursive walks, bulk workers, SDK launches and clients.
var multiRootBudget = sync.OnceValues(func() (*semaphore.Weighted, int64) {
	var limit unix.Rlimit
	// If the process limit is unavailable, run one multi-root walk at a time.
	var capacity int64 = 1
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) == nil {
		capacity = max(1, int64(limit.Cur/4))
	}
	return semaphore.NewWeighted(capacity), capacity
})

func reserveScanRoots(ctx context.Context, options Options) (func(), error) {
	if len(options.Roots) < 2 {
		return nil, nil
	}
	slots, capacity := multiRootBudget()
	// Reserve all roots at once, before opening any. A single large walk
	// gets the whole budget and still has to open and verify every root.
	weight := min(int64(len(options.bindings)), capacity)
	if err := slots.Acquire(ctx, weight); err != nil {
		return nil, failure(contextCode(err), err)
	}
	return func() { slots.Release(weight) }, nil
}
