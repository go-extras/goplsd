package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/service"
	"github.com/go-extras/goplsd/internal/version"
	"github.com/go-extras/goplsd/internal/workspace"
)

const queryHelp = `Usage: goplsd query [flags] QUESTION...

Answer questions about Go code in a shell line, where grep, sed or cat would
search the text. A question is one of

  Lease.Release       a function, method, type, field, variable or constant;
                      also lib.Foo of an imported package, or Foo|T.Method
  store.go:Open       the name as this file means it
  store.go:120        the declaration at a line, also store.go:120-160
  store.go  ./store   a file, or the directory of a package: its declarations

A name gives the source of the declaration. These flags select another answer
for the questions after them, up to the next of these flags. At the end of the
line, they are about the questions before them:

  --refs         all uses, also through interfaces
  --callers      the functions that call it
  --callees      the functions that it calls
  --source       the source, together with the others, or of a whole file
  --errors       the compiler errors of a file
  --search       the questions are parts of names
  --package      the questions are import paths: the API of these packages

For example, this shows the source of Open and all uses of Close and Lease:

  goplsd query Open --refs Close Lease

These flags are about all questions:

  --tests        --search looks in _test.go files, too
  -C DIR         answer about the project of this directory
  --runtime-dir  the runtime directory of the service

The project is the one of the current directory, also in a new worktree or
clone. While it loads, the answer can be partial, and says so. The exit status
is 1 if no question has an answer.
`

// queryTool is the MCP tool that answers.
const queryTool = "go_query"

// symbolInFile is a name together with the file in which it has a meaning.
var symbolInFile = regexp.MustCompile(`^(.+\.go):([\pL_].*)$`)

type queryOptions struct {
	runtimeDir string
	dir        string
	tests      bool
	questions  []queryArgument
}

// queryArgument is a question of the command line with the flags for it.
type queryArgument struct {
	text  string
	flags []string
}

const (
	searchFlag  = "search"
	packageFlag = "package"
)

// queryShows are the flags that select parts of an answer, in its order.
var queryShows = []struct{ flag, show string }{
	{"source", "source"}, {"refs", "references"}, {"callers", "callers"}, {"callees", "callees"}, {"errors", "diagnostics"},
}

type queryQuestion struct {
	Symbol  string   `json:"symbol,omitempty"`
	File    string   `json:"file,omitempty"`
	Package string   `json:"package,omitempty"`
	Search  string   `json:"search,omitempty"`
	Tests   bool     `json:"include_tests,omitempty"`
	Show    []string `json:"show,omitempty"`
}

func runQuery(ctx context.Context, args []string, stdout, stderr io.Writer, build version.Info) int {
	opt, err := parseQuery(args)
	if errors.Is(err, flag.ErrHelp) {
		return write(stdout, stderr, queryHelp)
	}
	if err != nil {
		return fail(stderr, err, exitUsage)
	}
	text, answered, cut, err := ask(ctx, opt, build)
	if err != nil {
		return fail(stderr, withoutService(err), exitFailure)
	}
	if !answered {
		// The text has the words of the MCP tools.
		write(stderr, stderr, text+"\nIn goplsd query, -C sets dir, and --search is go_search.\n")
		return exitFailure
	}
	if code := write(stdout, stderr, text+"\n"); code != exitOK || !cut {
		return code
	}
	// A filter such as grep hides the note in the text.
	return write(stderr, stderr, "goplsd: The answer is long, so a part of it is cut. Ask for less in one command.\n")
}

// withoutService says what helps if the command cannot reach the service.
func withoutService(err error) error {
	switch {
	case !errors.Is(err, errNoService):
		return err
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("this shell must not connect to goplsd, probably because of a sandbox; use %s, the MCP tool of goplsd, instead", queryTool)
	}
	return errors.New("goplsd is not running; goplsd daemon start starts the installed service, and goplsd serve starts one without an installation")
}

func parseQuery(args []string) (queryOptions, error) {
	var opt queryOptions
	cache, err := os.UserCacheDir()
	if err != nil {
		return opt, err
	}
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opt.runtimeDir, "runtime-dir", filepath.Join(cache, "goplsd", "run"), "")
	fs.StringVar(&opt.dir, "C", ".", "")
	fs.BoolVar(&opt.tests, "tests", false, "")
	var flags, next []string // for the questions so far, and since the last one
	choose := func(name string) {
		fs.BoolFunc(name, "", func(value string) error {
			on, err := strconv.ParseBool(value)
			if on && !slices.Contains(next, name) {
				next = append(next, name)
			}
			return err
		})
	}
	choose(searchFlag)
	choose(packageFlag)
	for _, s := range queryShows {
		choose(s.flag)
	}
	first := 0 // of the questions with the same flags
	for rest, plain := args, false; !plain; rest = fs.Args()[1:] {
		if err := fs.Parse(rest); err != nil {
			return opt, err
		}
		if fs.NArg() == 0 {
			break
		}
		if len(next) != 0 {
			flags, next, first = next, nil, len(opt.questions)
		}
		opt.questions = append(opt.questions, queryArgument{fs.Arg(0), flags})
		if parsed := len(rest) - fs.NArg(); parsed > 0 && rest[parsed-1] == "--" {
			plain = true // All others are questions, too.
			for _, text := range fs.Args()[1:] {
				opt.questions = append(opt.questions, queryArgument{text, flags})
			}
		}
	}
	if len(opt.questions) == 0 {
		return opt, errors.New("query needs a name, a place or a file; run goplsd query --help")
	}
	for _, name := range next { // Flags at the end have no question after them.
		if !slices.Contains(flags, name) {
			flags = append(slices.Clip(flags), name)
		}
	}
	for i := range opt.questions[first:] {
		opt.questions[first+i].flags = flags
	}
	searches := false
	for _, question := range opt.questions {
		searches = searches || slices.Contains(question.flags, searchFlag)
		if len(question.flags) > 1 && (slices.Contains(question.flags, searchFlag) || slices.Contains(question.flags, packageFlag)) {
			return opt, errors.New("--search and --package cannot be combined with each other or with another answer")
		}
	}
	if opt.tests && !searches {
		return opt, errors.New("--tests requires --search; the other answers include the test files")
	}
	for _, path := range []*string{&opt.runtimeDir, &opt.dir} {
		if *path, err = filepath.Abs(*path); err != nil {
			return opt, err
		}
	}
	// The service answers with paths below the project without links.
	if canonical, err := project.CanonicalPath(opt.dir); err == nil {
		opt.dir = canonical
	}
	return opt, nil
}

// question returns the query for one argument. Paths are relative to dir, as in
// other shell commands. One that does not exist there can still be the end of a
// path in the project.
func (opt queryOptions) question(asked queryArgument) queryQuestion {
	argument := asked.text
	switch {
	case slices.Contains(asked.flags, searchFlag):
		return queryQuestion{Search: argument, Tests: opt.tests}
	case slices.Contains(asked.flags, packageFlag):
		return queryQuestion{Package: argument}
	}
	var show []string
	for _, s := range queryShows {
		if slices.Contains(asked.flags, s.flag) {
			show = append(show, s.show)
		}
	}
	existing := func(path string) string {
		if absolute := filepath.Join(opt.dir, path); !filepath.IsAbs(path) && exists(absolute) {
			return absolute
		}
		return path
	}
	if match := symbolInFile.FindStringSubmatch(argument); match != nil {
		return queryQuestion{Symbol: match[2], File: existing(match[1]), Show: show}
	}
	if file, lines, ok := strings.Cut(argument, ".go:"); ok {
		return queryQuestion{Symbol: existing(file+".go") + ":" + lines, Show: show}
	}
	// A name such as store could also be a directory. A shell command would
	// mean the directory only with a separator.
	if filepath.Ext(argument) == ".go" || argument == "." || argument == ".." || strings.ContainsAny(argument, `/`+string(filepath.Separator)) && exists(existing(argument)) {
		return queryQuestion{File: existing(argument), Show: show}
	}
	return queryQuestion{Symbol: argument, Show: show}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// projectDir returns the directory that selects the project. Above the only
// module of a checkout, it is this module, as for an MCP client that starts
// there.
func projectDir(ctx context.Context, dir string) string {
	if workspace.ModuleOf(dir) != "" {
		return dir
	}
	if checkout := workspace.CheckoutOf(dir); checkout != "" {
		if module, err := onlyModule(ctx, checkout); err == nil && module != "" {
			return module
		}
	}
	return dir // The answer names the modules to choose from.
}

// ask sends the questions to the service as an MCP client. The project of the
// directory loads or stays loaded as for any other client.
func ask(ctx context.Context, opt queryOptions, build version.Info) (text string, answered, cut bool, resultErr error) {
	queries := make([]queryQuestion, len(opt.questions))
	for i, argument := range opt.questions {
		queries[i] = opt.question(argument)
	}
	// With a look-up, the service can register the project. The look-up itself
	// finds none, because each call names its directory.
	request := service.Request{Version: service.ProtocolVersion, Operation: "mcp", Lookup: rand.Text(),
		Selection: bridge.Selection{CWD: opt.dir, Multi: true, Resilient: true}}
	conn, reader, reply, err := send(ctx, opt.runtimeDir, request)
	if err != nil {
		return "", false, false, err
	}
	if reply.Error != nil {
		return "", false, false, errors.Join(fmt.Errorf("%s: %s", reply.Error.Code, reply.Error.Message), closeSocket(conn))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", false, false, errors.Join(err, closeSocket(conn))
	}
	chosen, err := control(ctx, opt.runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "mcp.select", Lookup: request.Lookup, Selection: request.Selection})
	if err == nil && chosen.Error != nil {
		err = fmt.Errorf("%s: %s", chosen.Error.Code, chosen.Error.Message)
	}
	if err != nil {
		return "", false, false, errors.Join(err, closeSocket(conn))
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "goplsd-query", Version: build.Version}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: io.NopCloser(reader), Writer: conn}, nil)
	if err != nil {
		return "", false, false, errors.Join(err, closeSocket(conn))
	}
	defer func() { resultErr = errors.Join(resultErr, session.Close()) }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: queryTool, Meta: mcp.Meta{bridge.ShellKey: true}, Arguments: map[string]any{"queries": queries, "dir": projectDir(ctx, opt.dir)}})
	if err != nil {
		return "", false, false, err
	}
	var answer strings.Builder
	for _, content := range result.Content {
		if part, ok := content.(*mcp.TextContent); ok {
			answer.WriteString(part.Text)
		}
	}
	_, cut = result.Meta[bridge.ShellKey]
	return strings.TrimRight(answer.String(), "\n"), !result.IsError, cut, nil
}
