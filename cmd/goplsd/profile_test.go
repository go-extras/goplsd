package main

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestHeapProfile(t *testing.T) {
	c := qt.New(t)
	for _, args := range [][]string{nil, {"mcp"}, {"daemon", "install"}, {"lsp"}} {
		c.Assert(sampleBrokerHeap(args, ""), qt.IsFalse)
	}
	for _, cfg := range []string{"memprofilerate=0", "gctrace=1,memprofilerate=524288", "memprofilerate=1,gctrace=1"} {
		c.Assert(sampleBrokerHeap([]string{"serve", "--engine"}, cfg), qt.IsFalse)
	}
	c.Assert(sampleBrokerHeap([]string{"serve"}, "gctrace=1"), qt.IsTrue)
	c.Assert(sampleBrokerHeap([]string{"serve", "--share-packages"}, ""), qt.IsTrue)
}
