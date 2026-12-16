package cli

import "runtime/debug"

// The broker retains its indexes alongside native backends or, with package
// sharing, alongside the analysis heap. At the runtime default of 100 the
// space between collections can grow to the size of the live data. Limit
// that headroom in the native service and in the Linux sharing broker.
const serviceGCPercent = 50

// tuneServiceGC applies serviceGCPercent to this process unless the
// environment sets GOGC, which the runtime has already applied. Child
// processes keep their own defaults, because the environment is unchanged.
func tuneServiceGC(lookup func(string) (string, bool)) bool {
	if _, ok := lookup("GOGC"); ok {
		return false
	}
	debug.SetGCPercent(serviceGCPercent)
	return true
}
