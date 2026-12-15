package cgotools

import (
	"context"
	"io"
)

// Run dispatches an invocation of an adapter selected by the engine's
// private build environment. Ordinary broker invocations are left alone.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool) {
	if code, selected := runCompiler(ctx, args, stdin, stdout, stderr); selected {
		return code, true
	}
	return runPkgConfig(ctx, args, stdout, stderr)
}
