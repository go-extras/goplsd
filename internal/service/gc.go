package service

import (
	"os"
	"runtime/debug"
)

// The native broker retains its indexes alongside backend processes.
// Limit its heap headroom. The embedded engine keeps the runtime target
// because it also allocates the syntax and type data during attachment.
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
