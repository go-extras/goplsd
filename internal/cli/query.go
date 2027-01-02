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
  store.go:Open       the name as this file means it; ./store:Open is the one of
                      a package
  store.go:120        the declaration at a line, also store.go:120-160
  store.go  ./store   a file, or the directory of a package: its declarations

A name gives the source of the declaration. These flags select another answer
for the questions after them, up to the next of these flags. At the end of the
line, they are about the questions before them, and so is one that follows each
question, as in a.go --errors b.go --errors:

  --refs         all uses, also through interfaces
  --callers      the functions that call it
  --callees      the functions that it calls
  --source       the source, together with the others, or of a whole file
  --errors       the compiler errors of the module, and what go vet finds in
                 these files or packages; goplsd query --errors and a pattern
                 such as ./... are only about the module
  --search       the questions are parts of names
  --package      the questions are import paths: the API of these packages

For example, this shows the source of Open and all uses of Close and Lease:

  goplsd query Open --refs Close Lease

Instead of questions, one flag asks about a change. Then the arguments are
files or directories that limit it:

  --changed REV  the declarations that are new, changed or removed since the
                 last common commit with a revision such as origin/main, also if
                 they are not committed; a range such as v1.0..v1.1 works, too.
                 --source, --refs, --callers, --callees and --errors add these
                 answers about the new and the changed ones

  goplsd query --changed origin/main --refs

These flags are about all questions:

  --tests        --search, --callers and --callees look in _test.go files, too;
                 the other answers always do, except --package
  -C DIR         answer about the project of this directory
  --runtime-dir  the runtime directory of the service

The names of the go_query tool work, too: --references, --diagnostics, --outline,
--include-tests, --dir and --show callers,callees.

There is no flag for build tags. The source, the lists, --refs, --callers and
--search also show what the build of the project leaves out.

The project is the one of the current directory, also in a new worktree or
clone. While it loads, the answer can be partial, and says so. The exit status
is 1 if no question has an answer.
`

// queryTool is the MCP tool that answers.
const queryTool = "go_query"

type queryOptions struct {
	runtimeDir string
	dir        string
	tests      bool
	tags       string // without a meaning
	questions  []queryArgument

	changed string   // a revision or a range, or "" without --changed
	paths   []string // the limits for it
	shows   []string // the answers about its declarations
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

// queryShows are the flags that select parts of an answer, in its order. The
// name of a part works as a flag, too, because agents know it from the tool.
var queryShows = []struct{ flag, show string }{
	{"outline", "outline"}, {"source", "source"}, {"refs", "references"}, {"callers", "callers"}, {"callees", "callees"}, {"errors", "diagnostics"},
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
	if opt.tags != "" {
		write(stderr, stderr, "goplsd: --tags has no effect. The source, the lists, --refs, --callers and --search also show what the build of the project leaves out.\n")
	}
	if opt.changed != "" {
		return runChanged(ctx, opt, stdout, stderr, build)
	}
	queries := make([]queryQuestion, len(opt.questions))
	for i, argument := range opt.questions {
		queries[i] = opt.question(argument)
	}
	answer, err := ask(ctx, opt, queries, build)
	if err != nil {
		return fail(stderr, withoutService(err), exitFailure)
	}
	if answer.failed {
		// The text has the words of the MCP tools.
		write(stderr, stderr, answer.text+"\nIn goplsd query, -C sets dir, --search is go_search, and --tests sets include_tests.\n")
		return exitFailure
	}
	return writeAnswer(stdout, stderr, answer.text+"\n", answer, "Ask for less in one command.")
}

// queryAnswer is an answer of the service.
type queryAnswer struct {
	text       string
	failed     bool // No question has an answer.
	cut        bool
	incomplete bool // There was no time to find all errors.
}

// writeAnswer repeats the notes in the text for standard error, because a
// filter such as grep hides them. Without a line about an error, an agent would
// take the packages for checked. So this note comes first: a filter such as head
// can end the command while it writes the text.
func writeAnswer(stdout, stderr io.Writer, text string, answer queryAnswer, shorter string) int {
	if answer.incomplete {
		if code := write(stderr, stderr, "goplsd: There was no time for a complete check. The line with INCOMPLETE says what is missing. Repeat the command for the rest.\n"); code != exitOK {
			return code
		}
	}
	code := write(stdout, stderr, text)
	if code == exitOK && answer.cut {
		code = write(stderr, stderr, "goplsd: The answer is long, so a part of it is cut. "+shorter+"\n")
	}
	return code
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
	opt.dir = "."
	for _, name := range []string{"C", "dir"} {
		fs.StringVar(&opt.dir, name, opt.dir, "")
	}
	for _, name := range []string{"tests", "include-tests", "include_tests"} {
		fs.BoolVar(&opt.tests, name, false, "")
	}
	fs.StringVar(&opt.tags, "tags", "", "")
	fs.StringVar(&opt.changed, changedFlag, "", "")
	var flags, next []string // for the questions so far, and since the last one
	add := func(name string) {
		if !slices.Contains(next, name) {
			next = append(next, name)
		}
	}
	choose := func(alias, name string) {
		fs.BoolFunc(alias, "", func(value string) error {
			on, err := strconv.ParseBool(value)
			if on {
				add(name)
			}
			return err
		})
	}
	choose(searchFlag, searchFlag)
	choose(packageFlag, packageFlag)
	for _, s := range queryShows {
		choose(s.flag, s.flag)
		if s.show != s.flag {
			choose(s.show, s.flag)
		}
	}
	fs.Func("show", "", func(value string) error {
		for name := range strings.FieldsFuncSeq(value, func(r rune) bool { return r == ',' || r == '|' }) {
			i := slices.IndexFunc(queryShows, func(s struct{ flag, show string }) bool { return name == s.flag || name == s.show })
			if i < 0 {
				return fmt.Errorf("%q is none of outline, source, references, callers, callees and diagnostics", name)
			}
			add(queryShows[i].flag)
		}
		return nil
	})
	first := 0              // of the questions with the same flags
	var between [][]string  // the flags right before each question
	plainQuestions := false // after --
	for rest := args; !plainQuestions; rest = fs.Args()[1:] {
		if err := fs.Parse(rest); errors.Is(err, flag.ErrHelp) {
			return opt, err
		} else if err != nil {
			return opt, fmt.Errorf("%w; goplsd query --help lists the flags", err)
		}
		if fs.NArg() == 0 {
			break
		}
		between = append(between, next)
		if len(next) != 0 {
			flags, next, first = next, nil, len(opt.questions)
		}
		opt.questions = append(opt.questions, queryArgument{fs.Arg(0), flags})
		if parsed := len(rest) - fs.NArg(); parsed > 0 && rest[parsed-1] == "--" {
			plainQuestions = true // All others are questions, too.
			for _, text := range fs.Args()[1:] {
				opt.questions = append(opt.questions, queryArgument{text, flags})
			}
		}
	}
	about := false
	fs.Visit(func(set *flag.Flag) { about = about || set.Name == changedFlag })
	switch {
	case about:
		err = opt.aboutChange(next)
	case len(opt.questions) == 0 && slices.Equal(next, []string{"errors"}):
		opt.questions = []queryArgument{{flags: next}} // about the whole module
	case len(opt.questions) == 0:
		err = errors.New("query needs a name, a place or a file; run goplsd query --help")
	case !plainQuestions && len(between[0]) == 0 && len(next) != 0 && !slices.ContainsFunc(between[1:], func(flags []string) bool { return !sameFlags(flags, next) }):
		// In a.go --errors b.go --errors, each flag is for the question before it.
		err = opt.endFlags(0, next, nil)
	default:
		err = opt.endFlags(first, flags, next)
	}
	if err != nil {
		return opt, err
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

// sameFlags compares flags in any order. Each has them only once.
func sameFlags(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(name string) bool { return !slices.Contains(b, name) })
}

// endFlags gives the flags after the last question to those from first on, which
// have the same flags already. It also checks all of them.
func (opt *queryOptions) endFlags(first int, flags, last []string) error {
	for _, name := range last {
		if !slices.Contains(flags, name) {
			flags = append(slices.Clip(flags), name)
		}
	}
	for i := range opt.questions[first:] {
		opt.questions[first+i].flags = flags
	}
	for _, question := range opt.questions {
		if len(question.flags) > 1 && (slices.Contains(question.flags, searchFlag) || slices.Contains(question.flags, packageFlag)) {
			return errors.New("--search and --package cannot be combined with each other or with another answer")
		}
	}
	return nil
}

// aboutChange takes the arguments as the limits of --changed. The place of the
// other flags has no meaning with it.
func (opt *queryOptions) aboutChange(flags []string) error {
	if from, _ := revisionsOf(opt.changed); from == "" {
		return errors.New("--changed needs a revision such as origin/main or HEAD")
	}
	for _, argument := range opt.questions {
		opt.paths = append(opt.paths, argument.text)
		flags = append(flags, argument.flags...)
	}
	opt.questions = nil
	if slices.Contains(flags, searchFlag) || slices.Contains(flags, packageFlag) {
		return errors.New("--changed cannot be combined with --search or --package")
	}
	for _, s := range queryShows {
		if s.show != "outline" && slices.Contains(flags, s.flag) {
			opt.shows = append(opt.shows, s.show)
		}
	}
	return nil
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
	// A pattern of the go command is no path. Windows ignores the dots at the
	// end of a name and would find the directory.
	if directory, all := strings.CutSuffix(filepath.ToSlash(argument), "/..."); all {
		if directory = filepath.FromSlash(directory); directory != "." && !filepath.IsAbs(directory) {
			argument = filepath.Join(opt.dir, directory) + "/..."
		}
		return queryQuestion{File: argument, Show: show}
	}
	tests := opt.tests && aboutCalls(show)
	existing := func(path string) string {
		if absolute := filepath.Join(opt.dir, path); !filepath.IsAbs(path) && exists(absolute) {
			return absolute
		}
		return path
	}
	if place, name, ok := bridge.SymbolIn(argument); ok {
		return queryQuestion{Symbol: name, File: existing(place), Tests: tests, Show: show}
	}
	if file, lines, ok := strings.Cut(argument, ".go:"); ok {
		return queryQuestion{Symbol: existing(file+".go") + ":" + lines, Tests: tests, Show: show}
	}
	if place, name, ok := strings.Cut(argument, ":"); ok && name != "" && isDirectory(filepath.Join(opt.dir, place)) {
		return queryQuestion{Symbol: name, File: existing(place), Tests: tests, Show: show}
	}
	// A name such as store could also be a directory. A shell command would
	// mean the directory only with a separator.
	if filepath.Ext(argument) == ".go" || bridge.IsPath(argument) || strings.ContainsAny(argument, `/`+string(filepath.Separator)) && exists(existing(argument)) {
		return queryQuestion{File: existing(argument), Show: show}
	}
	return queryQuestion{Symbol: argument, Tests: tests, Show: show}
}

// aboutCalls reports whether an answer looks in test files only if it is asked to.
func aboutCalls(show []string) bool {
	return slices.Contains(show, "callers") || slices.Contains(show, "callees")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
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
func ask(ctx context.Context, opt queryOptions, queries []queryQuestion, build version.Info) (answer queryAnswer, resultErr error) {
	// With a look-up, the service can register the project. The look-up itself
	// finds none, because each call names its directory.
	request := service.Request{Version: service.ProtocolVersion, Operation: "mcp", Lookup: rand.Text(),
		Selection: bridge.Selection{CWD: opt.dir, Multi: true, Resilient: true}}
	conn, reader, reply, err := send(ctx, opt.runtimeDir, request)
	if err != nil {
		return queryAnswer{}, err
	}
	if reply.Error != nil {
		return queryAnswer{}, errors.Join(fmt.Errorf("%s: %s", reply.Error.Code, reply.Error.Message), closeSocket(conn))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return queryAnswer{}, errors.Join(err, closeSocket(conn))
	}
	chosen, err := control(ctx, opt.runtimeDir, service.Request{Version: service.ProtocolVersion, Operation: "mcp.select", Lookup: request.Lookup, Selection: request.Selection})
	if err == nil && chosen.Error != nil {
		err = fmt.Errorf("%s: %s", chosen.Error.Code, chosen.Error.Message)
	}
	if err != nil {
		return queryAnswer{}, errors.Join(err, closeSocket(conn))
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "goplsd-query", Version: build.Version}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: io.NopCloser(reader), Writer: conn}, nil)
	if err != nil {
		return queryAnswer{}, errors.Join(err, closeSocket(conn))
	}
	defer func() { resultErr = errors.Join(resultErr, session.Close()) }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: queryTool, Meta: mcp.Meta{bridge.ShellKey: true}, Arguments: map[string]any{"queries": queries, "dir": projectDir(ctx, opt.dir)}})
	if err != nil {
		return queryAnswer{}, err
	}
	return answerOf(result), nil
}

func answerOf(result *mcp.CallToolResult) queryAnswer {
	var text strings.Builder
	for _, content := range result.Content {
		if part, ok := content.(*mcp.TextContent); ok {
			text.WriteString(part.Text)
		}
	}
	answer := queryAnswer{text: strings.TrimRight(text.String(), "\n"), failed: result.IsError}
	_, answer.cut = result.Meta[bridge.ShellKey]
	_, answer.incomplete = result.Meta[bridge.IncompleteKey]
	return answer
}
