package cli

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/version"
)

// The answer often goes to a filter, which hides the notes in the text.
func TestNotesForStandardError(t *testing.T) {
	const incomplete, cut = "goplsd: There was no time for a complete check. The line with INCOMPLETE says what is missing. Repeat the command for the rest.\n", "goplsd: The answer is long, so a part of it is cut. Ask for less.\n"
	for _, test := range []struct {
		answer queryAnswer
		want   string
	}{
		{queryAnswer{}, ""},
		{queryAnswer{incomplete: true}, incomplete},
		{queryAnswer{cut: true}, cut},
		{queryAnswer{cut: true, incomplete: true}, incomplete + cut},
	} {
		c := qt.New(t)
		var stdout, stderr strings.Builder
		c.Check(writeAnswer(&stdout, &stderr, "text\n", test.answer, "Ask for less."), qt.Equals, exitOK)
		c.Check(stdout.String(), qt.Equals, "text\n")
		c.Check(stderr.String(), qt.Equals, test.want)
	}
	// The end of a pipe can be gone before the command has written all.
	c := qt.New(t)
	var stderr strings.Builder
	c.Assert(writeAnswer(closedPipe{}, &stderr, "text\n", queryAnswer{incomplete: true}, ""), qt.Equals, exitFailure)
	c.Assert(stderr.String(), qt.Contains, incomplete)
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestAnswerOfTheTool(t *testing.T) {
	text := []mcp.Content{&mcp.TextContent{Text: "one\n"}, &mcp.TextContent{Text: "two\n\n"}}
	for _, test := range []struct {
		result mcp.CallToolResult
		want   queryAnswer
	}{
		{mcp.CallToolResult{Content: text}, queryAnswer{text: "one\ntwo"}},
		{mcp.CallToolResult{Content: text, IsError: true}, queryAnswer{text: "one\ntwo", failed: true}},
		{mcp.CallToolResult{Content: text, Meta: mcp.Meta{bridge.ShellKey: 2.0}}, queryAnswer{text: "one\ntwo", cut: true}},
		{mcp.CallToolResult{Content: text, Meta: mcp.Meta{bridge.IncompleteKey: true}}, queryAnswer{text: "one\ntwo", incomplete: true}},
	} {
		c := qt.New(t)
		c.Check(answerOf(&test.result), qt.Equals, test.want)
	}
}

func TestQueryQuestions(t *testing.T) {
	c := qt.New(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	c.Assert(os.MkdirAll(in("internal/store"), 0o700), qt.IsNil)
	c.Assert(os.Mkdir(in("lease"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(in("internal/store/store.go"), nil, 0o600), qt.IsNil)
	refs := []string{"references"}
	for _, test := range []struct {
		arguments string
		want      []queryQuestion
	}{
		{"Lease.Release", []queryQuestion{{Symbol: "Lease.Release"}}},
		{"Foo|T.Method lib.Foo", []queryQuestion{{Symbol: "Foo|T.Method"}, {Symbol: "lib.Foo"}}},
		{"lease", []queryQuestion{{Symbol: "lease"}}}, // A name, although a directory has it, too.
		{"./lease", []queryQuestion{{File: in("lease")}}},
		{"internal/store", []queryQuestion{{File: in("internal/store")}}},
		{".", []queryQuestion{{File: dir}}},
		{"example.com/lib.Foo", []queryQuestion{{Symbol: "example.com/lib.Foo"}}},
		{"internal/store/store.go", []queryQuestion{{File: in("internal/store/store.go")}}},
		{"store.go", []queryQuestion{{File: "store.go"}}}, // The service knows where it is.
		{"internal/store/store.go:Store.Open", []queryQuestion{{Symbol: "Store.Open", File: in("internal/store/store.go")}}},
		{"internal/store:Store.Open|Close", []queryQuestion{{Symbol: "Store.Open|Close", File: in("internal/store")}}},
		{"./lease:Open --refs", []queryQuestion{{Symbol: "Open", File: in("lease"), Show: refs}}},
		{"other/store:Open", []queryQuestion{{Symbol: "Open", File: "other/store"}}},
		{"lease:Open", []queryQuestion{{Symbol: "Open", File: in("lease")}}},
		{"other:Open", []queryQuestion{{Symbol: "other:Open"}}}, // The service takes other as the name of a package.
		{"./absent internal/absent ../absent", []queryQuestion{{File: "./absent"}, {File: "internal/absent"}, {File: "../absent"}}},
		{"store.go:Open|Close", []queryQuestion{{Symbol: "Open|Close", File: "store.go"}}},
		{"internal/store/store.go:120", []queryQuestion{{Symbol: in("internal/store/store.go") + ":120"}}},
		{"store.go:120-160", []queryQuestion{{Symbol: "store.go:120-160"}}},
		{"Open --refs Close", []queryQuestion{{Symbol: "Open"}, {Symbol: "Close", Show: refs}}},
		{"Open Close --refs", []queryQuestion{{Symbol: "Open", Show: refs}, {Symbol: "Close", Show: refs}}},
		{"--refs Open --refs Close Lease", []queryQuestion{{Symbol: "Open", Show: refs}, {Symbol: "Close", Show: refs}, {Symbol: "Lease", Show: refs}}},
		{"Open --refs Close --callers", []queryQuestion{{Symbol: "Open"}, {Symbol: "Close", Show: []string{"references", "callers"}}}},
		{"Open --refs Close --refs", []queryQuestion{{Symbol: "Open", Show: refs}, {Symbol: "Close", Show: refs}}},
		{"Open --refs --callers Close --refs --callers", []queryQuestion{
			{Symbol: "Open", Show: []string{"references", "callers"}}, {Symbol: "Close", Show: []string{"references", "callers"}},
		}},
		{"Open --refs Close Lease --refs", []queryQuestion{{Symbol: "Open"}, {Symbol: "Close", Show: refs}, {Symbol: "Lease", Show: refs}}},
		{"--callers Open --refs --source Close", []queryQuestion{{Symbol: "Open", Show: []string{"callers"}}, {Symbol: "Close", Show: []string{"source", "references"}}}},
		{"Open --search Lease --package net/http --refs Close", []queryQuestion{{Symbol: "Open"}, {Search: "Lease"}, {Package: "net/http"}, {Symbol: "Close", Show: refs}}},
		{"Lease --search", []queryQuestion{{Search: "Lease"}}},
		{"Open --search Lease --tests", []queryQuestion{{Symbol: "Open"}, {Search: "Lease", Tests: true}}},
		{"--refs=false Open", []queryQuestion{{Symbol: "Open"}}},
		{"--callees --callers --source Open", []queryQuestion{{Symbol: "Open", Show: []string{"source", "callers", "callees"}}}},
		{"internal/store/store.go --errors", []queryQuestion{{File: in("internal/store/store.go"), Show: []string{"diagnostics"}}}},
		{"--errors", []queryQuestion{{Show: []string{"diagnostics"}}}}, // of the whole module
		{"./... --errors", []queryQuestion{{File: "./...", Show: []string{"diagnostics"}}}},
		{"internal/... --errors", []queryQuestion{{File: in("internal") + "/...", Show: []string{"diagnostics"}}}},
		{"Open --errors --source Close --source --errors", []queryQuestion{
			{Symbol: "Open", Show: []string{"source", "diagnostics"}}, {Symbol: "Close", Show: []string{"source", "diagnostics"}},
		}},
		{"./internal/store --errors", []queryQuestion{{File: in("internal/store"), Show: []string{"diagnostics"}}}},
		{"--search Lease open", []queryQuestion{{Search: "Lease"}, {Search: "open"}}},
		{"--search --tests Lease", []queryQuestion{{Search: "Lease", Tests: true}}},
		{"--package net/http", []queryQuestion{{Package: "net/http"}}},
		{"-- -x", []queryQuestion{{Symbol: "-x"}}},
		{"Open --refs -- -x --callers", []queryQuestion{{Symbol: "Open"}, {Symbol: "-x", Show: refs}, {Symbol: "--callers", Show: refs}}},
		{"--search Lease --search", []queryQuestion{{Search: "Lease"}}},
		{"--refs Open --callers --refs", []queryQuestion{{Symbol: "Open", Show: []string{"references", "callers"}}}},
		// The names of the tool.
		{"--references Open --diagnostics internal/store/store.go", []queryQuestion{{Symbol: "Open", Show: refs}, {File: in("internal/store/store.go"), Show: []string{"diagnostics"}}}},
		{"--show callers,refs Open --show=outline|errors store.go", []queryQuestion{{Symbol: "Open", Show: []string{"references", "callers"}}, {File: "store.go", Show: []string{"outline", "diagnostics"}}}},
		{"--include-tests --search Lease", []queryQuestion{{Search: "Lease", Tests: true}}},
		{"--tests Open --callers store.go:120 internal/store:Open --refs Close", []queryQuestion{
			{Symbol: "Open"}, {Symbol: "store.go:120", Tests: true, Show: []string{"callers"}}, {Symbol: "Open", File: in("internal/store"), Tests: true, Show: []string{"callers"}}, {Symbol: "Close", Show: refs},
		}},
		{"-tags integration Open", []queryQuestion{{Symbol: "Open"}}},
	} {
		t.Run(test.arguments, func(t *testing.T) {
			c := qt.New(t)
			opt, err := parseQuery(append([]string{"-C", dir}, strings.Fields(test.arguments)...))
			c.Assert(err, qt.IsNil)
			c.Assert(opt.dir, qt.Equals, dir)
			var questions []queryQuestion
			for _, asked := range opt.questions {
				questions = append(questions, opt.question(asked))
			}
			c.Assert(questions, qt.DeepEquals, test.want)
		})
	}
}

func TestQueryUsage(t *testing.T) {
	c := qt.New(t)
	for _, test := range []struct{ arguments, want string }{
		{"", "query needs a name, a place or a file.*"},
		{"--refs", "query needs a name, a place or a file.*"},
		{"--unknown Open", "flag provided but not defined.*"},
		{"--search --refs Open", "--search and --package cannot be combined.*"},
		{"--search --package Open", "--search and --package cannot be combined.*"},
		{"--package --source net/http", "--search and --package cannot be combined.*"},
		{"Close --search Open --refs", "--search and --package cannot be combined.*"},
		{"--refs=maybe Open", "invalid boolean value.*"},
		{"--show uses Open", `invalid value "uses" for flag -show: "uses" is none of outline, source, references, callers, callees and diagnostics; .*`},
	} {
		_, err := parseQuery(strings.Fields(test.arguments))
		c.Assert(err, qt.ErrorMatches, test.want, qt.Commentf(test.arguments))
	}
	_, err := parseQuery([]string{"Open", "--help"})
	c.Assert(err, qt.ErrorIs, flag.ErrHelp)

	// The answer has paths without links, and so have the questions.
	parent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(parent, link); err == nil {
		opt, err := parseQuery([]string{"-C", link, "."})
		c.Assert(err, qt.IsNil)
		c.Assert(opt.dir, qt.Equals, parent)
	}

	var stdout, stderr strings.Builder
	c.Assert(Run([]string{"query", "--help"}, &stdout, &stderr, version.Info{}), qt.Equals, exitOK)
	c.Assert(stdout.String(), qt.Equals, queryHelp)
	c.Assert(stderr.String(), qt.Equals, "")
}

func TestQueryWithoutService(t *testing.T) {
	c := qt.New(t)
	var stdout, stderr strings.Builder
	parent, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	missing := filepath.Join(parent, "run")
	c.Assert(Run([]string{"query", "--runtime-dir", missing, "Open"}, &stdout, &stderr, version.Info{}), qt.Equals, exitFailure)
	c.Assert(stdout.String(), qt.Equals, "")
	c.Assert(stderr.String(), qt.Matches, "goplsd: goplsd is not running; goplsd daemon start .*\n")

	c.Assert(withoutService(noService(&os.SyscallError{Syscall: "connect", Err: syscall.EPERM})), qt.ErrorMatches, "this shell must not connect to goplsd, .*; use go_query, .*")
	other := errors.New("other")
	c.Assert(withoutService(other), qt.Equals, other)
}
