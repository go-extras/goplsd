// Command goplsd provides the development entry point for the shared Go service.
package main

import (
	"os"

	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/version"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, version.Current()))
}
