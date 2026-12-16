package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/manager"
)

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
			return idleGeneration{s.disk, s.editor}, s.idle
		}, func() { releases = append(releases, index) })
		c.Assert(releases, qt.DeepEquals, []int{7, 11, 13})
		c.Assert(time.Since(start), qt.Equals, time.Duration(len(samples))*idleSampleInterval)
	})
}

func TestIdleGenerationWaitsForAdmission(t *testing.T) {
	c := qt.New(t)
	s := &Service{manager: &manager.Manager{}, editors: &editor.Registry{}}
	done, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	_, idle := s.idleGeneration()
	c.Assert(idle, qt.IsFalse)
	done()
	_, idle = s.idleGeneration()
	c.Assert(idle, qt.IsTrue)
	s.shutdownStarted = true
	_, idle = s.idleGeneration()
	c.Assert(idle, qt.IsFalse)
}
