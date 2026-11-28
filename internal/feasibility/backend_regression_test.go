package feasibility

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestEvidenceSanitizePaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		root string
	}{
		{name: "plain", root: "private-root"},
		{name: "spaces", root: "private root"},
		{name: "escaped characters", root: "private#root%"},
		{name: "unicode", root: "private-\u010d"},
		{name: "quoted", root: "private\"root"},
		{name: "HTML escaped", root: "private & root"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := filepath.Join(t.TempDir(), test.root)
			path := filepath.Join(root, "worktree-a", "api.go")
			data, err := json.Marshal(map[string]string{
				"path": path, "slash_path": filepath.ToSlash(path), "uri": keeperFileURI(path),
			})
			c.Assert(err, qt.IsNil)
			var report map[string]string
			c.Assert(json.Unmarshal(newEvidence(root).sanitize(data), &report), qt.IsNil)
			c.Assert(report["path"], qt.Equals, filepath.Join("<ROOT>", "worktree-a", "api.go"))
			c.Assert(report["slash_path"], qt.Equals, "<ROOT>/worktree-a/api.go")
			c.Assert(report["uri"], qt.Equals, "file://<ROOT>/worktree-a/api.go")
		})
	}
}

func TestFixtureDisablesPackageDrivers(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOPACKAGESDRIVER", "/unavailable-fixture-package-driver")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := fixture(t, ctx, newEvidence(t.TempDir()))
	c.Assert(f.goEnv["GOPACKAGESDRIVER"], qt.Equals, "off")
	var drivers []string
	for _, entry := range f.env {
		if strings.HasPrefix(entry, "GOPACKAGESDRIVER=") {
			drivers = append(drivers, entry)
		}
	}
	c.Assert(drivers, qt.DeepEquals, []string{"GOPACKAGESDRIVER=off"})
}

func TestBackendDiscoveryRequiresOwnedLoggedListeners(t *testing.T) {
	t.Parallel()
	const (
		mcp   = "127.0.0.1:43127"
		debug = "127.0.0.1:39219"
		lsp   = "127.0.0.1:51483"
		logs  = "Gopls MCP daemon: listening on " + mcp + "\ndebug server listening at http://localhost:39219\n"
	)
	tests := []struct {
		name      string
		logs      string
		listeners []string
		ready     bool
		err       string
	}{
		{name: "complete", logs: logs, listeners: []string{mcp, debug, lsp}, ready: true},
		{name: "complete CRLF", logs: strings.ReplaceAll(logs, "\n", "\r\n"), listeners: []string{mcp, debug, lsp}, ready: true},
		{name: "missing MCP", logs: logs, listeners: []string{debug, lsp}},
		{name: "missing debug", logs: logs, listeners: []string{mcp, lsp}},
		{name: "LSP not yet bound", logs: logs, listeners: []string{mcp, debug}},
		{name: "partial debug port", logs: "Gopls MCP daemon: listening on " + mcp + "\ndebug server listening at http://localhost:392", listeners: []string{mcp, debug}},
		{name: "missing debug newline", logs: strings.TrimSuffix(logs, "\n"), listeners: []string{mcp, debug, lsp}},
		{name: "extra owned listener", logs: logs, listeners: []string{mcp, debug, lsp, "127.0.0.1:32100"}, err: "ambiguous owned LSP listeners"},
		{name: "same MCP and debug", logs: strings.ReplaceAll(logs, "43127", "39219"), listeners: []string{debug, lsp}, err: "selected the debug address"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			b := &backend{log: &boundedLog{}}
			_, err := b.log.Write([]byte(test.logs))
			c.Assert(err, qt.IsNil)
			ready, err := b.discoverEndpoints(test.listeners)
			if test.err != "" {
				c.Assert(err, qt.IsNotNil)
				c.Assert(err.Error(), qt.Contains, test.err)
			} else {
				c.Assert(err, qt.IsNil)
			}
			c.Assert(ready, qt.Equals, test.ready)
			if ready {
				c.Assert(b.lsp, qt.Equals, lsp)
				c.Assert(b.mcp, qt.Equals, "http://"+mcp)
				c.Assert(b.debug, qt.Equals, debug)
			}
		})
	}
}

func TestBackendDiscoveryWaitsForCompleteLogRecord(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	b := &backend{log: &boundedLog{}}
	_, err := b.log.Write([]byte("debug server listening at http://localhost:39219\nGopls MCP daemon: listening on 127.0.0.1:431"))
	c.Assert(err, qt.IsNil)
	listeners := []string{"127.0.0.1:39219", "127.0.0.1:43127"}
	ready, err := b.discoverEndpoints(listeners)
	c.Assert(err, qt.IsNil)
	c.Assert(ready, qt.IsFalse)
	_, err = b.log.Write([]byte("27\n"))
	c.Assert(err, qt.IsNil)
	ready, err = b.discoverEndpoints(listeners)
	c.Assert(err, qt.IsNil)
	c.Assert(ready, qt.IsFalse)
	ready, err = b.discoverEndpoints(append(listeners, "127.0.0.1:51483"))
	c.Assert(err, qt.IsNil)
	c.Assert(ready, qt.IsTrue)
	c.Assert(b.lsp, qt.Equals, "127.0.0.1:51483")
	c.Assert(b.mcp, qt.Equals, "http://127.0.0.1:43127")
}
