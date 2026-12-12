// Package engine runs the forked gopls core inside the broker process.
//
// This is the first step of #341 (see docs/shared-engine-architecture.md).
// The engine serves ordinary gopls sessions from one cache. It does not yet
// share packages across worktrees, and no production route uses it.
package engine

import (
	"context"
	"io"
	"net"

	"golang.org/x/tools/gopls/goplsdengine"
)

// Engine serves LSP sessions without a backend process.
type Engine struct {
	core *goplsdengine.Engine
}

// New returns an engine with a new process-wide cache. The core writes its
// own log to log; that setting is process-wide and replaces the standard
// error that the core would otherwise use.
func New(log io.Writer) *Engine {
	goplsdengine.SetLog(log)
	return &Engine{core: goplsdengine.New()}
}

// ServeLSP serves one LSP session over conn. It returns when the connection
// ends or ctx is done.
func (e *Engine) ServeLSP(ctx context.Context, conn net.Conn) error {
	return e.core.ServeLSP(ctx, conn)
}
