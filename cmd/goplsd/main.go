// Command goplsd provides the development entry point for the shared Go service.
package main

import (
	"context"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/go-extras/goplsd/internal/cgotools"
	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/version"
)

// Every heap profile sample with a new call stack adds a bucket that the
// runtime never frees, so a long-running broker grows with each load cycle.
// Nothing in the product reads a heap profile. Turn sampling off for the
// Linux and macOS servers before workers start, unless GODEBUG sets a rate.
func disableBrokerHeapProfile(goos string, args []string, godebug string) bool {
	if goos != "linux" && goos != "darwin" {
		return false
	}
	server := len(args) > 0 && args[0] == "serve" ||
		len(args) > 1 && args[0] == "daemon" && (args[1] == "run" || args[1] == "launch")
	return server && !strings.Contains(godebug, "memprofilerate=")
}

func main() {
	if disableBrokerHeapProfile(runtime.GOOS, os.Args[1:], os.Getenv("GODEBUG")) {
		runtime.MemProfileRate = 0
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if code, selected := cgotools.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); selected {
		cancel()
		os.Exit(code)
	}
	code := cli.RunContext(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version.Current())
	cancel()
	os.Exit(code)
}
