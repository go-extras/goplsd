package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/version"
)

func TestRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		code int
		out  string
		err  string
	}{
		{name: "no arguments", out: "Usage: goplsd"},
		{name: "help command", args: []string{"help"}, out: "Usage: goplsd"},
		{name: "short help", args: []string{"-h"}, out: "Usage: goplsd"},
		{name: "long help", args: []string{"--help"}, out: "Usage: goplsd"},
		{name: "version command", args: []string{"version"}, out: "goplsd v0.1.0 (revision abc123"},
		{name: "version flag", args: []string{"--version"}, out: "goplsd v0.1.0 (revision abc123"},
		{name: "unknown command", args: []string{"missing"}, code: 2, err: `unknown command "missing"`},
		{name: "help of a command", args: []string{"mcp", "--auto-project", "--help"}, out: "Usage: goplsd mcp [flags]"},
		{name: "short help of a command", args: []string{"serve", "-h"}, out: "--max-contexts INT\n        maximum warm keepers (default 24, or 8 without shared packages)"},
		{name: "help of a subcommand", args: []string{"project", "add", "--help"}, out: "Usage: goplsd project add [flags]"},
		{name: "help of a group", args: []string{"project", "--help"}, out: "  refresh   Look for"},
		{name: "extra version argument", args: []string{"version", "ignored"}, code: 2, err: "does not accept arguments"},
		{name: "extra help argument", args: []string{"--help", "ignored"}, code: 2, err: "does not accept arguments"},
		{name: "missing backend manifest", args: []string{"serve", "--backend", "gopls"}, code: 2, err: "requires --backend"},
		{name: "missing backend", args: []string{"serve", "--backend-manifest", "manifest.json"}, code: 2, err: "requires --backend"},
		{name: "empty backend flag", args: []string{"serve", "--backend="}, code: 2, err: "requires --backend"},
		{name: "disabled engine needs backend", args: []string{"serve", "--engine=false"}, code: 2, err: "requires --backend"},
		{name: "native cannot share", args: []string{"serve", "--backend", "gopls", "--backend-manifest", "manifest.json", "--share-packages"}, code: 2, err: "requires the embedded engine"},
		{name: "mixed empty engines", args: []string{"serve", "--engine", "--backend="}, code: 2, err: "does not use --backend"},
		{name: "install refuses partial backend", args: []string{"daemon", "install", "--backend-manifest", "manifest.json"}, code: 2, err: "requires --backend"},
		{name: "update refuses mixed engines", args: []string{"daemon", "update", "--engine", "--backend", "gopls"}, code: 2, err: "does not use --backend"},
		{name: "start cannot change selection", args: []string{"daemon", "start", "--engine=false"}, code: 2, err: "require daemon install or update"},
		{name: "rollback cannot change sharing", args: []string{"daemon", "rollback", "--share-packages=false"}, code: 2, err: "require daemon install or update"},
		{name: "mixed engines", args: []string{"serve", "--engine", "--backend", "gopls"}, code: 2, err: "does not use --backend"},
		{name: "service requires positive startup time", args: []string{"serve", "--initialization-timeout=0"}, code: 2, err: "must be positive"},
		{name: "service rejects negative startup time", args: []string{"serve", "--initialization-timeout=-1m"}, code: 2, err: "must be positive"},
		{name: "client cannot change startup time", args: []string{"mcp", "--initialization-timeout=3m"}, code: 2, err: "flag provided but not defined"},
		{name: "service requires positive inventory budget", args: []string{"serve", "--max-inventory-bytes", "0"}, code: 2, err: "must be positive"},
		{name: "service rejects a saturated inventory budget", args: []string{"serve", "--max-inventory-bytes", "9223372036854775807"}, code: 2, err: "below the maximum"},
		{name: "service accepts explicit inventory budget", args: []string{"serve", "--max-inventory-bytes", "805306368", "--engine=false"}, code: 2, err: "requires --backend"},
		{name: "client cannot change inventory budget", args: []string{"status", "--max-inventory-bytes", "805306368"}, code: 2, err: "flag provided but not defined"},
		{name: "MCP conflicting selection", args: []string{"mcp", "--root", "/tmp", "--context", "ctx"}, code: 2, err: "cannot be combined"},
		{name: "LSP requires explicit selection", args: []string{"lsp"}, code: 2, err: "requires --auto-project or one explicit"},
		{name: "MCP editor conflicts with root", args: []string{"mcp", "--editor-session", "session", "--root", "/tmp"}, code: 2, err: "cannot be combined"},
		{name: "MCP editor conflicts with multi", args: []string{"mcp", "--editor-session", "session", "--multi"}, code: 2, err: "cannot be combined"},
		{name: "hybrid conflicts with indexed", args: []string{"mcp", "--hybrid", "--indexed"}, code: 2, err: "cannot be combined"},
		{name: "hybrid conflicts with editor", args: []string{"mcp", "--hybrid", "--editor-session", "session"}, code: 2, err: "cannot be combined"},
		{name: "LSP rejects hybrid MCP", args: []string{"lsp", "--root", "/tmp", "--hybrid"}, code: 2, err: "requires single-context MCP"},
		{name: "LSP rejects MCP attachment", args: []string{"lsp", "--editor-session", "session"}, code: 2, err: "exclusive"},
		{name: "LSP rejects unsafe client name", args: []string{"lsp", "--root", "/tmp", "--client-name", "a\nb"}, code: 2, err: "single-line"},
		{name: "projects need subcommand", args: []string{"project"}, code: 2, err: "requires a subcommand"},
		{name: "status rejects positional", args: []string{"status", "unexpected"}, code: 2, err: "unexpected positional"},
		{name: "doctor rejects unknown flag", args: []string{"doctor", "--missing"}, code: 2, err: "flag provided but not defined"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			var stdout, stderr strings.Builder
			build := version.Info{Version: "v0.1.0", Revision: "abc123", SourceDate: "2026-11-28", GoVersion: "go1.27.4", Platform: "linux/amd64"}
			c.Assert(cli.Run(test.args, &stdout, &stderr, build), qt.Equals, test.code)
			if test.out == "" {
				c.Assert(stdout.String(), qt.Equals, "")
			} else {
				c.Assert(stdout.String(), qt.Contains, test.out)
			}
			if test.err == "" {
				c.Assert(stderr.String(), qt.Equals, "")
			} else {
				c.Assert(stderr.String(), qt.Contains, test.err)
			}
		})
	}
}

func TestOutputFailure(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var stderr strings.Builder
	c.Assert(cli.Run([]string{"version"}, failingWriter{}, &stderr, version.Info{}), qt.Equals, 1)
	c.Assert(stderr.String(), qt.Contains, "write output")
	c.Assert(cli.Run([]string{"missing"}, io.Discard, failingWriter{}, version.Info{}), qt.Equals, 1)
}

func TestServeCapturesGoEnvironmentBeforeStarting(t *testing.T) {
	c := qt.New(t)
	goExecutable, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	t.Setenv("GOCACHE", "relative-cache")
	var stdout, stderr strings.Builder
	code := cli.RunContext(context.Background(), []string{
		"serve", "--backend", filepath.Join(t.TempDir(), "gopls"),
		"--backend-manifest", filepath.Join(t.TempDir(), "backend.json"),
		"--go", goExecutable,
	}, strings.NewReader(""), &stdout, &stderr, version.Info{})
	c.Assert(code, qt.Equals, 1)
	c.Assert(stdout.String(), qt.Equals, "")
	c.Assert(stderr.String(), qt.Contains, "explicit GOCACHE path is invalid")
}

func TestUnavailableServiceJSON(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	var stdout, stderr strings.Builder
	code := cli.Run([]string{"status", "--runtime-dir", filepath.Join(base, "not-running"), "--json"}, &stdout, &stderr, version.Info{})
	c.Assert(code, qt.Equals, 1)
	c.Assert(json.Valid([]byte(stdout.String())), qt.IsTrue)
	c.Assert(stdout.String(), qt.Contains, `"code":"backend_failure"`)
	c.Assert(stderr.String(), qt.Equals, "")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}
