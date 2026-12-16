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

// Profiles of a long-running broker can keep thousands of allocation
// stacks alive past the last workspace. Use coarser heap sampling for the
// Linux and macOS servers. Set it once before workers start and honor GODEBUG.
func sampleBrokerHeap(goos string, args []string, godebug string) bool {
	if goos != "linux" && goos != "darwin" {
		return false
	}
	return len(args) > 0 && args[0] == "serve" && !strings.Contains(godebug, "memprofilerate=")
}

func main() {
	if sampleBrokerHeap(runtime.GOOS, os.Args[1:], os.Getenv("GODEBUG")) {
		runtime.MemProfileRate = 8 << 20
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
