package service

import (
	"context"
	"os"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestHeapPolicy(t *testing.T) {
	c := qt.New(t)
	for _, key := range []string{"GOGC", "GOMEMLIMIT"} {
		t.Setenv(key, "")
		c.Assert(os.Unsetenv(key), qt.IsNil)
	}
	c.Assert(trimSharedHeap(false), qt.IsFalse)
	c.Assert(trimSharedHeap(true), qt.Equals, runtime.GOOS == "linux")
	for _, key := range []string{"GOGC", "GOMEMLIMIT"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "off")
			qt.New(t).Assert(trimSharedHeap(true), qt.IsFalse)
		})
	}
}

func TestHeapSampling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		var s Service
		s.watchHeap(ctx)
		qt.New(t).Assert(ctx.Err(), qt.ErrorIs, context.DeadlineExceeded)
	})
}

// Model a server that has an extra GiB of live objects. Neither a large
// live heap nor old, already charged garbage should cause repeated work.
func TestReclaimBetweenBursts(t *testing.T) {
	const mib = 1 << 20
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var attempts []int
		var n int
		h := heapUsage{live: 1024 * mib, objects: 1024 * mib, allocated: 2048 * mib}
		reclaimBetweenBursts(ctx, func() heapUsage {
			n++
			switch n {
			case 4:
				h.free = 511 * mib // One MiB below the threshold.
			case 5:
				h.objects += mib
				h.allocated += 9 * mib // Busy.
			case 6:
				h.allocated += 8 * mib // First quiet interval.
			case 7:
				h.allocated += 8 * mib // Reclaim.
			case 8:
				h.allocated += 512 * mib // No second attempt for 15 seconds.
			case 23:
				h.allocated += 511 * mib // No new burst yet.
			case 38:
				h.allocated += mib // Complete the next burst while still quiet.
			case 39:
				h.allocated += 512 * mib
			case 53:
				cancel() // Cancellation just as another attempt becomes due.
			}
			return h
		}, func() { attempts = append(attempts, n) })
		c.Assert(attempts, qt.DeepEquals, []int{7, 22, 38})
		c.Assert(time.Since(start), qt.Equals, 53*time.Second)
	})
}
