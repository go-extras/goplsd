package main

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestHeapProfile(t *testing.T) {
	c := qt.New(t)
	c.Assert(disableBrokerHeapProfile("other", []string{"serve"}, ""), qt.IsFalse)
	for _, goos := range []string{"linux", "darwin"} {
		for _, args := range [][]string{nil, {"mcp"}, {"daemon"}, {"daemon", "install"}, {"lsp"}} {
			c.Assert(disableBrokerHeapProfile(goos, args, ""), qt.IsFalse)
		}
		for _, cfg := range []string{"memprofilerate=0", "gctrace=1,memprofilerate=524288", "memprofilerate=1,gctrace=1"} {
			c.Assert(disableBrokerHeapProfile(goos, []string{"serve", "--engine"}, cfg), qt.IsFalse)
		}
		c.Assert(disableBrokerHeapProfile(goos, []string{"serve"}, "gctrace=1"), qt.IsTrue)
		c.Assert(disableBrokerHeapProfile(goos, []string{"serve", "--share-packages"}, ""), qt.IsTrue)
		// The login service runs these.
		c.Assert(disableBrokerHeapProfile(goos, []string{"daemon", "run", "--install-dir", "/x"}, ""), qt.IsTrue)
		c.Assert(disableBrokerHeapProfile(goos, []string{"daemon", "launch", "/x/goplsd"}, ""), qt.IsTrue)
	}
}
