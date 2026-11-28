package cli_test

import (
	"io"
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
		{name: "extra version argument", args: []string{"version", "ignored"}, code: 2, err: "does not accept arguments"},
		{name: "extra help argument", args: []string{"--help", "ignored"}, code: 2, err: "does not accept arguments"},
		{name: "service unavailable", args: []string{"serve"}, code: 2, err: "not implemented"},
		{name: "MCP unavailable", args: []string{"mcp"}, code: 2, err: "not implemented"},
		{name: "LSP unavailable", args: []string{"lsp"}, code: 2, err: "not implemented"},
		{name: "projects unavailable", args: []string{"project"}, code: 2, err: "not implemented"},
		{name: "status unavailable", args: []string{"status"}, code: 2, err: "not implemented"},
		{name: "doctor unavailable", args: []string{"doctor"}, code: 2, err: "not implemented"},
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}
