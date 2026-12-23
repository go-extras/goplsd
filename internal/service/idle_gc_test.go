package service

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/manager"
)

func TestIdleReleaseRetiresPooledBuffers(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("two-cycle idle release runs on Linux and macOS")
	}
	c := qt.New(t)
	var pool sync.Pool
	for range 16 {
		pool.Put(new([4096]byte))
	}
	// A pool may discard an entry early. Check the collection count too
	// so a missing first collection still fails under the race detector.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	releaseIdleMemory()
	runtime.ReadMemStats(&after)
	c.Assert(after.NumForcedGC-before.NumForcedGC >= 2, qt.IsTrue)
	c.Assert(pool.Get(), qt.IsNil)
}

func TestReclaimIdleMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		samples := []struct {
			disk, editor uint64
			idle         bool
		}{
			{0, 0, true}, {0, 0, true}, // No sessions since startup.
			{1, 0, true}, {1, 1, true}, // A reconnect ended between samples.
			{1, 1, false},              // An open editor or a disk context is still retiring.
			{1, 1, true}, {1, 1, true}, // First idle period.
			{1, 1, true}, {1, 1, true}, // No repeated collections.
			{1, 2, true}, {1, 2, true}, // A new editor.
			{2, 2, true}, {2, 2, true}, // A new disk context.
			{3, 2, true}, {3, 2, true}, // Shutdown during the second sample.
		}
		var releases []int
		index := 0
		start := time.Now()
		reclaimIdleMemory(ctx, func() (idleGeneration, bool) {
			s := samples[index]
			index++
			if index == len(samples) {
				cancel()
			}
			return idleGeneration{disk: s.disk, editor: s.editor}, s.idle
		}, func() { releases = append(releases, index) })
		c.Assert(releases, qt.DeepEquals, []int{7, 11, 13})
		c.Assert(time.Since(start), qt.Equals, time.Duration(len(samples))*idleSampleInterval)
	})
}

func TestForgetPeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		var calls int
		start := time.Now()
		forgetPeriodically(ctx, forgetInterval, func() {
			calls++
			if calls == 3 {
				cancel()
			}
		})
		c.Assert(calls, qt.Equals, 3)
		c.Assert(time.Since(start), qt.Equals, 3*forgetInterval)
	})
}

// Clients keep their projects for days. The time of the last request then
// tells one idle period from the next.
func TestSilentProjectsAreIdle(t *testing.T) {
	c := qt.New(t)
	m, err := manager.New(&closeErrorFactory{}, manager.DefaultOptions())
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(m.Close(context.Background()), qt.ErrorMatches, "(?s)private cleanup cause.*") })
	s := &Service{manager: m, editors: &editor.Registry{}}
	acquire := func(name string) *manager.Lease {
		lease, err := m.Acquire(t.Context(), manager.Spec{Key: name, ContextID: name, ProjectID: name, Root: t.TempDir(), ShardKey: "shard"}, "client", 0)
		c.Assert(err, qt.IsNil)
		t.Cleanup(func() { c.Check(lease.Release(), qt.IsNil) })
		return lease
	}
	acquire("a")
	_, idle := s.idleGeneration(time.Now())
	c.Assert(idle, qt.IsFalse)
	first, idle := s.idleGeneration(time.Now().Add(silence))
	c.Assert(idle, qt.IsTrue)
	again, idle := s.idleGeneration(time.Now().Add(2 * silence))
	c.Assert(idle, qt.IsTrue)
	c.Assert(again, qt.Equals, first)
	acquire("b")
	_, idle = s.idleGeneration(time.Now())
	c.Assert(idle, qt.IsFalse)
	next, idle := s.idleGeneration(time.Now().Add(silence))
	c.Assert(idle, qt.IsTrue)
	c.Assert(next.used.After(first.used), qt.IsTrue)
}

func TestIdleGenerationWaitsForAdmission(t *testing.T) {
	c := qt.New(t)
	s := &Service{manager: &manager.Manager{}, editors: &editor.Registry{}}
	done, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	_, idle := s.idleGeneration(time.Now())
	c.Assert(idle, qt.IsFalse)
	done()
	_, idle = s.idleGeneration(time.Now())
	c.Assert(idle, qt.IsTrue)
	s.shutdownStarted = true
	_, idle = s.idleGeneration(time.Now())
	c.Assert(idle, qt.IsFalse)
}
