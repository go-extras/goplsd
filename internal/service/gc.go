package service

import (
	"os"
	"runtime/debug"
)

// The broker retains its indexes alongside native backends or, with package
// sharing, alongside the analysis heap. At the runtime default of 100 the
// space between collections can grow to the size of the live data. Limit
// that headroom in the native service and in the sharing broker on Linux and macOS.
const serviceGCPercent = 50

// TuneServiceGC applies serviceGCPercent to this process unless the
// environment sets GOGC, which the runtime has already applied. Child
// processes keep their own defaults, because the environment is unchanged.
func TuneServiceGC() func() {
	if _, ok := os.LookupEnv("GOGC"); ok {
		return func() {}
	}
	previous := debug.SetGCPercent(serviceGCPercent)
	return func() { debug.SetGCPercent(previous) }
}
