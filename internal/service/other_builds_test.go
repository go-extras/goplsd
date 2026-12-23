package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

func TestLeftOutCacheForgetsTheOldestContext(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var cache leftOutCache
	first := cache.entry("0")
	for i := range maxLeftOutContexts - 1 {
		cache.entry(strconv.Itoa(i + 1))
	}
	c.Assert(cache.entry("0"), qt.Equals, first)
	cache.entry("new")
	c.Assert(cache.entries, qt.HasLen, maxLeftOutContexts)
	c.Assert(cache.entries["1"], qt.IsNil)
	c.Assert(cache.entry("0"), qt.Equals, first)
}

// A call waits for another one with the same context only as long as it can.
func TestLeftOutFilesWaitWithTheCall(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	binding := &checkedBinding{service: &Service{}, resolved: workspace.Context{ID: "context"}}
	entry := binding.service.leftOut.entry(binding.resolved.ID)
	entry.turn <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err := binding.leftOutFiles(ctx, nil, watch.Snapshot{})
	c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
}
