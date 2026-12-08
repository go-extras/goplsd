package service

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/manager"
)

// A restarted daemon derives the same context ID and restarts generations at
// one, so only the backend epoch can keep its first indexed identity apart
// from the one a client held before the restart.
func TestIndexedEpochDiffersAcrossDaemonLives(t *testing.T) {
	c := qt.New(t)
	spec := manager.Spec{ShardKey: indexedPrefix + "shard", GoExecutable: "/usr/bin/false"}
	seen := make(map[uint64]bool)
	for range 8 {
		pool, err := newIndexPool(manager.Options{MaxInitializations: 1}, nil)
		c.Assert(err, qt.IsNil)
		group := pool.acquire(spec)
		c.Assert(group.epoch, qt.Not(qt.Equals), uint64(0))
		c.Assert(group.epoch>>63, qt.Equals, uint64(0), qt.Commentf("an epoch near the top could wrap to zero"))
		c.Assert(seen[group.epoch], qt.IsFalse, qt.Commentf("epoch %d repeated in a new daemon life", group.epoch))
		seen[group.epoch] = true
		// The same daemon keeps its counter: a later group gets a newer epoch.
		next := pool.acquire(manager.Spec{ShardKey: indexedPrefix + "other", GoExecutable: "/usr/bin/false"})
		c.Assert(next.epoch, qt.Equals, group.epoch+1)
	}
}
