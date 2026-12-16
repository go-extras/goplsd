package main

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestHeapProfile(t *testing.T) {
	c := qt.New(t)
	c.Assert(sampleBrokerHeap("other", []string{"serve"}, ""), qt.IsFalse)
	for _, goos := range []string{"linux", "darwin"} {
		for _, args := range [][]string{nil, {"mcp"}, {"daemon", "install"}, {"lsp"}} {
			c.Assert(sampleBrokerHeap(goos, args, ""), qt.IsFalse)
		}
		for _, cfg := range []string{"memprofilerate=0", "gctrace=1,memprofilerate=524288", "memprofilerate=1,gctrace=1"} {
			c.Assert(sampleBrokerHeap(goos, []string{"serve", "--engine"}, cfg), qt.IsFalse)
		}
		c.Assert(sampleBrokerHeap(goos, []string{"serve"}, "gctrace=1"), qt.IsTrue)
		c.Assert(sampleBrokerHeap(goos, []string{"serve", "--share-packages"}, ""), qt.IsTrue)
	}
}
