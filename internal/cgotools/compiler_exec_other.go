//go:build !unix

package cgotools

// Non-Unix systems forward through a child process.
func passthrough(_, _, _ []string) error { return nil }
