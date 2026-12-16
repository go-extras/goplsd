package service

import (
	"os"
	"runtime"
)

// On Apple silicon a collection during concurrent worktree admission can
// spend more CPU time marking the shared heap than serving the requests.
// Limit Go parallelism in the sharing broker only. Leave the environment
// alone so that Go commands and other child processes keep their defaults.
const darwinSharedProcs = 10

func limitSharedParallelism() func() {
	_, configured := os.LookupEnv("GOMAXPROCS")
	if configured || runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" || runtime.GOMAXPROCS(0) <= darwinSharedProcs {
		return func() {}
	}
	previous := runtime.GOMAXPROCS(darwinSharedProcs)
	return func() { runtime.GOMAXPROCS(previous) }
}
