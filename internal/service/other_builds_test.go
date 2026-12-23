package service

import (
	"strconv"
	"testing"

	qt "github.com/frankban/quicktest"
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
