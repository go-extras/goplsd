package service

import (
	"os"
	"runtime"
	"testing"

	qt "github.com/frankban/quicktest"
)

// Exercise the actual process setting, including the return to an embedding
// caller. No parallel test can run while the process limit is temporarily set.
func TestSharedParallelism(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOMAXPROCS", "13")
	previous := runtime.GOMAXPROCS(13)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	restore := limitSharedParallelism()
	c.Assert(runtime.GOMAXPROCS(0), qt.Equals, 13)
	restore()

	c.Assert(os.Unsetenv("GOMAXPROCS"), qt.IsNil)
	want := 13
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		want = 10
	}
	restore = limitSharedParallelism()
	c.Assert(runtime.GOMAXPROCS(0), qt.Equals, want)
	_, exists := os.LookupEnv("GOMAXPROCS")
	c.Assert(exists, qt.IsFalse)
	restore()
	c.Assert(runtime.GOMAXPROCS(0), qt.Equals, 13)

	runtime.GOMAXPROCS(2)
	restore = limitSharedParallelism()
	c.Assert(runtime.GOMAXPROCS(0), qt.Equals, 2)
	restore()
}
