// Command goplsd provides the development entry point for the shared Go service.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-extras/goplsd/internal/cgotools"
	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/version"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if code, selected := cgotools.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); selected {
		cancel()
		os.Exit(code)
	}
	code := cli.RunContext(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version.Current())
	cancel()
	os.Exit(code)
}
