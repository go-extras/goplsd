//go:build !linux && !darwin

package cgotools

import (
	"context"
	"os"
)

type compilerSelection struct{}

func newCompilerSelection(context.Context, *os.Root, []string, []string, string) *compilerSelection {
	return nil
}

func (*compilerSelection) matches(context.Context, *os.Root, []string, []string) bool {
	return false
}

func (*compilerSelection) capture(context.Context, compilerCall) bool { return false }

func (*compilerSelection) releaseSources() {}

func (*compilerCall) bindSearch(context.Context, compilerConfig) {}
func (*compilerSelection) carried(compilerCall) bool             { return false }
func (*compilerSelection) requiresFence() bool                   { return false }
