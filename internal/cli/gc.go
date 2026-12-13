package cli

import "runtime/debug"

// serviceGCPercent is the garbage collection target of a service process that
// supervises native gopls backends. Such a service keeps its indexes for its
// whole lifetime beside the native gopls processes. With the default target of 100 its heap may grow to
// twice the live data between collections; in the etcd acceptance run (#243)
// that headroom was most of the service's resident memory while a native
// backend loaded.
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
