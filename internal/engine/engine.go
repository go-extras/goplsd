// Package engine runs the forked gopls core inside the broker process.
//
// With sharing enabled, a session reuses a package that another session
// already type-checked when both worktrees hold it identically.
package engine

import (
	"context"
	"io"
	"net"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/goplsdengine"
)

// Engine serves LSP sessions without a backend process.
type Engine struct {
	core  *goplsdengine.Engine
	lists packageLists
}

// Options configure the embedded engine and its session factory.
type Options struct {
	// CgoToolAdapter is an absolute path to the executable that observes
	// compiler and pkg-config calls. The default is the running broker.
	CgoToolAdapter string
	// Log receives the core's own log instead of the standard error.
	Log io.Writer
	// Sharing reuses type-checked packages between sessions whose
	// worktrees hold the same package at different paths.
	Sharing bool
	// RetentionBytes bounds the Go source size of shared packages that the
	// process keeps for later sessions after no session uses them. Zero
	// selects the default, and a negative value keeps none.
	RetentionBytes int64
}

// Stats counts the core's loading, parsing, type-checking and analysis work
// in the process, and the shared packages it retains.
type Stats = goplsdengine.Stats

// ReadStats returns the process-wide counters.
func ReadStats() Stats { return goplsdengine.ReadStats() }

// ReleaseIdleMemory drops package results retained solely for reuse after
// the last active session. New arrivals can still share any live result.
func ReleaseIdleMemory() { goplsdengine.ReleaseIdleMemory() }

// New returns an engine with a new cache. Core options apply to the whole
// process, so all engines of a process must agree on them.
func New(options Options) *Engine {
	goplsdengine.SetLog(options.Log)
	goplsdengine.SetSharing(options.Sharing)
	retention := options.RetentionBytes
	if retention == 0 {
		retention = goplsdengine.DefaultSharingRetentionBytes
	}
	goplsdengine.SetSharingRetentionBytes(max(retention, 0))
	e := &Engine{core: goplsdengine.New()}
	e.lists.core = e.core
	if options.Sharing {
		enableSourceVerification(e.core)
	}
	return e
}

// MCPServer returns a server for the native MCP tools of the session with
// the given ID, or nil if the engine is not serving it.
func (e *Engine) MCPServer(sessionID string) *mcp.Server {
	return e.core.MCPServer(sessionID)
}

// ServeLSP serves one LSP session over conn. It returns when the connection
// ends or ctx is done.
func (e *Engine) ServeLSP(ctx context.Context, conn net.Conn) error {
	return e.core.ServeLSP(ctx, conn)
}
