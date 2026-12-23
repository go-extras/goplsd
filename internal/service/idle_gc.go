package service

import (
	"context"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/go-extras/goplsd/internal/engine"
)

// Clients stay connected for days. After this time without a request, the
// projects that they hold count as idle, too.
const silence = 5 * time.Minute

// Sample only the generation counters and the time of the last request. Idle
// decisions do not require copying the full set of projects or refreshing
// their last-use times.
type idleGeneration struct {
	disk, editor uint64
	used         time.Time // zero without contexts and editors
}

func (s *Service) idleGeneration(now time.Time) (idleGeneration, bool) {
	s.mu.Lock()
	busy := s.operations != 0 || s.upgrading || s.shutdownStarted
	s.mu.Unlock()
	if busy {
		return idleGeneration{}, false
	}
	disk, noContexts := s.manager.IdleGeneration()
	editors, noEditors := s.editors.IdleGeneration()
	generation := idleGeneration{disk: disk, editor: editors}
	for _, holder := range []struct {
		empty   bool
		lastUse func() (time.Time, bool)
	}{{noContexts, s.manager.LastUse}, {noEditors, s.editors.LastUse}} {
		if holder.empty {
			continue
		}
		used, quiet := holder.lastUse()
		if !quiet || now.Sub(used) < silence {
			return idleGeneration{}, false
		}
		if used.After(generation.used) {
			generation.used = used
		}
	}
	return generation, true
}

// Wait for two matching idle samples so a reconnect or a burst of short
// sessions can reuse the heap. Idle services can stop allocating before the
// runtime collects the last workspace. Pay for reclamation just once per
// generation, outside every admission lock. A new request may start at any
// time, so reclamation must be safe with live sessions.
const idleSampleInterval = 15 * time.Second

func reclaimIdleMemory(ctx context.Context, sample func() (idleGeneration, bool), release func()) {
	ticker := time.NewTicker(idleSampleInterval)
	defer ticker.Stop()
	var candidate, reclaimed idleGeneration
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now, idle := sample()
		if !idle || now == reclaimed {
			candidate = idleGeneration{}
			continue
		}
		if now != candidate {
			candidate = now
			continue
		}
		if ctx.Err() != nil {
			return
		}
		release()
		reclaimed = now
	}
}

// A busy service never reaches the idle release, so it forgets removed
// worktrees on this period as well.
const forgetInterval = time.Minute

func forgetPeriodically(ctx context.Context, interval time.Duration, forget func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			forget()
		}
	}
}

func releaseIdleMemory() {
	engine.ReleaseIdleMemory()
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// The first collection moves cached scratch buffers into the
		// sync.Pool victim caches. Let the collection in FreeOSMemory
		// discard those buffers before it releases the idle pages.
		runtime.GC()
	}
	debug.FreeOSMemory()
}
