// Package reminder names the goplsd call that answers what an agent is about
// to search in Go files with a shell command.
//
// It also tells an agent that a goplsd call is about another worktree than its
// shell, and what goplsd can do when the agent or a subagent starts. It runs as a
// hook of an agent. It only adds a text. It never blocks, changes or approves a
// call, and it keeps no commands.
package reminder

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/mod/modfile"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/workspace"
)

const (
	// The events of an agent that have a text.
	beforeTool    = "PreToolUse"
	sessionStart  = "SessionStart" // also after a compaction
	subagentStart = "SubagentStart"
	// pause is the time without a reminder after one. An agent that prefers
	// its own way must not read the same text at every command.
	pause = 10 * time.Minute
	// usersPause replaces the pause for an agent that has used goplsd in the time
	// of recentUse. It has shown that the text helps it.
	usersPause = 2 * time.Minute
	recentUse  = 30 * time.Minute
	// forget is the age at which the mark of a session is removed.
	forget   = 24 * time.Hour
	maxInput = 1 << 20
	// maxQuestions limits one call that a reminder suggests.
	maxQuestions = 10
	// maxModules limits what one call loads. Agents rarely work in more.
	maxModules = 2
	// maxModuleSearch is how long the start of an agent can wait for the modules
	// of a large checkout.
	maxModuleSearch = 300 * time.Millisecond
)

// The texts for the start of an agent. A shell line of an agent has several
// steps, and a command can be one of them.
//
// In its auto mode, Claude Code tells the agent after this text to read files
// with cat, head and sed, and to search with grep, where that is the simpler
// route. Therefore the texts name these commands and say what is simpler.
const (
	shellIntroduction = `goplsd knows the Go code of this project with its types, scopes and build tags. For Go files, this shell command is the simpler route: use it wherever you would search with grep or rg, or read with cat, head or sed -n.
goplsd query Lease.Release lease.go:NewLease ./store:Open (source by name, without a search for the line)
goplsd query --refs Lease.Release (all uses, also through interfaces; --callers and --callees show calls)
goplsd query lease.go:120-160 (the declarations in these lines)
goplsd query store.go --source (the source of all declarations in a file)
goplsd query ./store store.go (what a package or a file declares)
goplsd query --search Lease (parts of names)
goplsd query --errors (after an edit: the compiler errors of the whole module, without a build)
goplsd query NewLease --refs Lease.Release --search Pool (several questions; each flag is for the ones after it)
goplsd query --changed origin/main --refs (the declarations that a branch changes, and all their uses; --source shows them as a whole)
The answers are exact. While the project loads, one can begin with PARTIAL ANSWER and miss something. Then repeat the command later. It works in each worktree. Comments, strings and other files still need a text search.`
	toolIntroduction = `goplsd knows the Go code of this project with its types, scopes and build tags. For Go files, its MCP tool go_query is the simpler route: use it wherever you would search with grep or rg, or read with cat, head or sed -n. One call takes several questions:
{"queries":[{"symbol":"Lease.Release"},{"symbol":"lease.go:120-160"},{"symbol":"NewLease","show":["references"]},{"search":"Lease"},{"file":"internal/store"},{"file":"store.go","show":["source"]}]}
The answers are exact. While the project loads, one can begin with PARTIAL ANSWER and miss something. Then repeat the call later. For another worktree, set dir. Comments, strings and other files still need a text search.`
)

// call is what Claude Code and Codex tell a hook about a tool call. Codex
// calls its shell Bash, too, and has the directory of the command in cwd.
type call struct {
	Event   string `json:"hook_event_name"`
	Session string `json:"session_id"`
	Agent   string `json:"agent_id"`
	Turn    string `json:"turn_id"` // Only Codex has it.
	Dir     string `json:"cwd"`
	Tool    string `json:"tool_name"`
	Input   struct {
		Command string `json:"command"`
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Type    string `json:"type"`

		// The places in a call of goplsd.
		Location string   `json:"dir"`
		File     string   `json:"file"`
		FromFile string   `json:"from_file"`
		Files    []string `json:"files"`
		Queries  []struct {
			File   string `json:"file"`
			Symbol string `json:"symbol"`
		} `json:"queries"`
	} `json:"tool_input"`
}

type answer struct {
	Output output `json:"hookSpecificOutput"`
}

type output struct {
	Event   string `json:"hookEventName"`
	Context string `json:"additionalContext"`
}

// Session is what Run needs to know besides the call.
type Session struct {
	// Project is the directory in which the agent was started, or "". goplsd
	// answers about this one by default. The shell of the agent can be in
	// another worktree, which has different code.
	Project string
	Marks   string // the directory for the time of the last reminders
	// Environment looks up a variable that the shell of the agent has, too.
	Environment func(string) (string, bool)
	Now         time.Time
	// Load, if set, receives the modules with the Go files that a command names
	// or searches. It is called after the reminder is written. At the start of an
	// agent, it receives the module or directory of the agent. It reports whether
	// goplsd is running.
	Load func(ctx context.Context, module string) bool
}

// Run reads one event of an agent. For a tool call, it writes a reminder if
// goplsd has a call for it.
func Run(ctx context.Context, stdin io.Reader, stdout io.Writer, s Session) error {
	data, err := io.ReadAll(io.LimitReader(stdin, maxInput+1))
	if err != nil {
		return err
	}
	if len(data) > maxInput {
		return nil // No look-up is that long.
	}
	var c call
	if err := json.Unmarshal(data, &c); err != nil {
		return fmt.Errorf("the input is not a tool call: %w", err)
	}
	switch c.Event {
	case beforeTool:
	case sessionStart, subagentStart:
		if text := introduction(ctx, c, s); text != "" {
			return write(stdout, c.Event, text)
		}
		return nil
	default:
		return nil
	}
	var noted error // It must not keep the agent from its answer.
	if c.asksGoplsd(s.Environment) {
		noted = noteUse(s.Marks, c.agent(), s.Now)
	}
	if text := wrongPlace(ctx, c, s.Project); text != "" {
		return errors.Join(write(stdout, c.Event, text), noted) // Each such answer is about the wrong code.
	}
	lookups, modules := c.search(ctx, s.Environment)
	written, err := writeIfDue(stdout, c.remind(lookups, s.Project), "", c, s)
	if !written && err == nil {
		_, err = writeIfDue(stdout, c.remindOfChange(s.Environment), "diff", c, s)
	}
	if s.Load != nil {
		for _, module := range modules {
			s.Load(ctx, module)
		}
	}
	return errors.Join(err, noted)
}

// writeIfDue writes a reminder, if there is one. Each topic has a pause of its
// own.
func writeIfDue(stdout io.Writer, text, topic string, c call, s Session) (written bool, err error) {
	if text == "" {
		return false, nil
	}
	session, wait := c.agent(), pause
	if usedLately(s.Marks, session, s.Now) {
		wait = usersPause
	}
	if topic != "" {
		session += "\x00" + topic
	}
	due, err := mark(s.Marks, session, s.Now, wait)
	if err != nil || !due {
		return false, err
	}
	return true, write(stdout, c.Event, text)
}

// introduction tells an agent about goplsd before its first question. A
// subagent does not get the instructions of the agent that started it.
func introduction(ctx context.Context, c call, s Session) string {
	if s.Load == nil || !filepath.IsAbs(c.Dir) {
		return ""
	}
	dir, err := project.CanonicalPath(c.Dir)
	if err != nil {
		return ""
	}
	place := moduleOf(dir)
	if place == "" {
		checkout := workspace.CheckoutOf(dir)
		if checkout == "" {
			return ""
		}
		search, cancel := context.WithTimeout(ctx, maxModuleSearch)
		defer cancel()
		modules, _ := workspace.Modules(search, checkout)
		if len(modules) == 0 {
			return ""
		}
		place = dir // Nobody knows yet which module the agent needs.
		if len(modules) == 1 {
			place = modules[0]
		}
	}
	if !s.Load(ctx, place) {
		return ""
	}
	if c.Turn != "" || s.Project == "" {
		return toolIntroduction // Codex keeps its shell away from goplsd.
	}
	return shellIntroduction
}

func write(stdout io.Writer, event, text string) error {
	return json.NewEncoder(stdout).Encode(answer{output{Event: event, Context: text}})
}

// wrongPlace tells an agent that a call of goplsd is about another checkout or
// module than the one in which the agent works. goplsd itself does not learn
// where the shell is.
func wrongPlace(ctx context.Context, c call, started string) string {
	// The name of the server is up to the user, as in mcp__goplsd__go_search.
	if !filepath.IsAbs(started) || !strings.HasPrefix(c.Tool, "mcp__") || !bridge.TakesDir(c.Tool[strings.LastIndex(c.Tool, "__")+2:]) {
		return ""
	}
	if c.Input.Location != "" {
		return ""
	}
	// A relative path is below the project of the session, too.
	absolute := func(path string) bool { return filepath.IsAbs(path) || strings.HasPrefix(path, "file://") }
	if slices.ContainsFunc(append([]string{c.Input.File, c.Input.FromFile}, c.Input.Files...), absolute) {
		return ""
	}
	// A symbol can be a list of names and places.
	all := func(list string) bool {
		return !slices.ContainsFunc(strings.Split(list, "|"), func(name string) bool { return !absolute(strings.TrimSpace(name)) })
	}
	elsewhere := 0
	for _, query := range c.Input.Queries {
		if absolute(query.File) || all(query.Symbol) {
			elsewhere++
		}
	}
	if elsewhere != 0 && elsewhere == len(c.Input.Queries) {
		return "" // Each query selects its own project.
	}
	started, errStarted := project.CanonicalPath(started)
	shell, errShell := project.CanonicalPath(c.Dir)
	if errStarted != nil || errShell != nil {
		return ""
	}
	works := moduleOf(shell)
	if works == "" || works == moduleOf(started) || coveredFrom(ctx, started, works) {
		return ""
	}
	data, err := json.Marshal(works)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("goplsd answers about %s here, but the shell is in %s. For the code there, repeat the call with \"dir\": %s.", started, works, data)
}

// coveredFrom reports whether goplsd includes a module if it starts in a
// directory of another one: both belong to a workspace, or the directory is
// above the only module of the checkout. A worktree is a checkout of its own.
func coveredFrom(ctx context.Context, started, module string) bool {
	checkout := workspace.CheckoutOf(started)
	if checkout == "" || checkout != workspace.CheckoutOf(module) {
		return false
	}
	all := closest(started, "go.work")
	if all == "" {
		return moduleOf(started) == ""
	}
	name := filepath.Join(all, "go.work")
	data, err := readSource(ctx, name)
	if err != nil {
		return true // Without the list, nobody knows it better than goplsd.
	}
	file, err := modfile.ParseWork(name, data, nil)
	return err != nil || slices.ContainsFunc(file.Use, func(use *modfile.Use) bool {
		return resolve(all, filepath.FromSlash(use.Path)) == module
	})
}

// search returns the look-ups of a call, and the modules of the Go files that
// it names or searches. A command such as cat store/a.go is no look-up.
func (c call) search(ctx context.Context, environment func(string) (string, bool)) (lookups []lookup, modules []string) {
	var places []string
	switch c.Tool {
	case "Bash":
		commands := parseShell(c.Input.Command, shell{dir: c.Dir, environment: environment})
		lookups, places = find(ctx, commands), goPlaces(commands)
	case "Grep":
		arguments := c.searchArguments()
		if l, ok := grepLookup("rg", arguments, c.Dir); ok {
			lookups = []lookup{l}
		}
		places = parseSearch("rg", arguments).goPlaces(c.Dir)
	}
	for _, l := range lookups {
		places = append(places, cmp.Or(l.file, l.place, l.dir))
	}
	for _, place := range places {
		if module := moduleOf(place); module != "" && !slices.Contains(modules, module) && len(modules) < maxModules {
			modules = append(modules, module)
		}
	}
	return lookups, modules
}

// remind names a shell command to a shell. An agent often asks several things in
// one line and filters the output, which a tool call cannot do. The sandbox of
// Codex keeps its shell away from the socket of goplsd.
func (c call) remind(lookups []lookup, started string) string {
	asked, searched := questions(lookups)
	if len(asked) == 0 {
		return ""
	}
	// The pattern can also match a parameter or a result.
	partial := !slices.ContainsFunc(asked, func(l lookup) bool { return l.tool != searchTool })
	if c.Tool == "Bash" && c.Turn == "" {
		command := "`" + shellQuery(asked, searched, c.Dir) + "`"
		if partial {
			return "This shell command finds declarations by a part of their name: " + command + "."
		}
		return "This shell command answers it without a text search: " + command + ". It knows types, scopes and build tags."
	}
	call := toolQuery(asked, searched, started)
	if partial {
		return "goplsd finds declarations by a part of their name: go_query " + call + "."
	}
	return "goplsd can answer this without a text search: go_query " + call + ". It knows types, scopes and build tags."
}

// remindOfChange names the shell command for a git diff. It lists the changed
// declarations without the service, so it also works in the sandbox of Codex.
func (c call) remindOfChange(environment func(string) (string, bool)) string {
	if c.Tool != "Bash" {
		return ""
	}
	query, revision := changedQuery(parseShell(c.Input.Command, shell{dir: c.Dir, environment: environment}), c.Dir)
	if query == "" {
		return ""
	}
	more := " Add --source for their complete source"
	if c.Turn == "" {
		more += ", or --refs for all their uses"
	}
	return "This shell command lists the Go declarations that have changed " + changedSince(revision) + ": `" + query + "`." + more + "."
}

// searchArguments returns the arguments of ripgrep for a call of the search tool
// of Claude Code.
func (c call) searchArguments() (arguments []word) {
	if c.Input.Glob != "" {
		arguments = append(arguments, word{text: "--glob"}, word{text: c.Input.Glob})
	}
	if c.Input.Type != "" {
		arguments = append(arguments, word{text: "--type"}, word{text: c.Input.Type})
	}
	arguments = append(arguments, word{text: "--regexp"}, word{text: c.Input.Pattern})
	if c.Input.Path != "" {
		arguments = append(arguments, word{text: "--"}, word{text: c.Input.Path})
	}
	return arguments
}

// question is one part of a call of go_query.
type question struct {
	Symbol string   `json:"symbol,omitempty"`
	File   string   `json:"file,omitempty"`
	Search string   `json:"search,omitempty"`
	Show   []string `json:"show,omitempty"`
}

// questions returns the look-ups that one call can answer, and the module of
// those without a file. A file selects its project itself. All others have to
// be about the same one.
func questions(lookups []lookup) (asked []lookup, searched string) {
	for _, l := range lookups {
		at := l.dir
		file := cmp.Or(l.file, l.place)
		if file != "" {
			at = filepath.Dir(file)
		}
		module := moduleOf(at)
		if module == "" || len(asked) == maxQuestions {
			continue
		}
		if file == "" {
			if searched != "" && searched != module {
				continue
			}
			searched = module
		}
		asked = append(asked, l)
	}
	return asked, searched
}

// toolQuery returns the input of go_query.
func toolQuery(asked []lookup, searched, started string) string {
	var input struct {
		Queries []question `json:"queries"`
		Dir     string     `json:"dir,omitempty"`
	}
	for _, l := range asked {
		next := question{File: l.file}
		switch names := strings.Join(l.symbols, "|"); l.tool {
		case usesTool:
			next.Symbol, next.Show = names, []string{"references"}
		case searchTool:
			next.Search = names
		default:
			next.Symbol = names
		}
		input.Queries = append(input.Queries, next)
	}
	if searched != moduleOf(started) {
		input.Dir = searched
	}
	data, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(data)
}

// shellQuery returns a shell line with goplsd query. A flag is for the
// questions after it. Paths are relative to the shell, or to the module if that
// is another one.
func shellQuery(asked []lookup, searched, dir string) string {
	module := searched
	if module == "" {
		module = moduleOf(cmp.Or(asked[0].file, asked[0].place))
	}
	elsewhere := module != moduleOf(dir)
	if elsewhere {
		dir = module
	}
	near := func(file string) string {
		if relative, err := filepath.Rel(dir, file); err == nil && moduleOf(file) == module {
			file = relative
		}
		if strings.HasPrefix(file, "-") {
			file = "./" + file // It would be a flag.
		}
		return filepath.ToSlash(file)
	}
	groups := []struct {
		tool, flag string
		arguments  []string
	}{{symbolTool, "", nil}, {usesTool, "--refs", nil}, {searchTool, "--search", nil}}
	for _, l := range asked {
		var arguments []string
		switch {
		case l.place != "":
			lines := strings.TrimPrefix(l.symbols[0], l.place)
			arguments = []string{near(l.place) + lines}
		case l.file != "" && len(l.symbols) == 0:
			arguments = []string{near(l.file)}
		default:
			for _, symbol := range l.symbols {
				if l.file != "" {
					symbol = near(l.file) + ":" + symbol
				}
				arguments = append(arguments, symbol)
			}
		}
		for i := range groups {
			if groups[i].tool != l.tool {
				continue
			}
			for _, argument := range arguments {
				if argument = quote(argument); !slices.Contains(groups[i].arguments, argument) {
					groups[i].arguments = append(groups[i].arguments, argument)
				}
			}
		}
	}
	words := []string{"goplsd query"}
	if elsewhere {
		words = append(words, "-C", quote(filepath.ToSlash(dir)))
	}
	for _, group := range groups {
		if group.flag != "" && len(group.arguments) != 0 {
			words = append(words, group.flag)
		}
		words = append(words, group.arguments...)
	}
	return strings.Join(words, " ")
}

// quote makes one word of the shell from a path or a name.
func quote(text string) string {
	special := func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_-./:,+@%~", r)
	}
	if !strings.HasPrefix(text, "~") && !strings.ContainsFunc(text, special) {
		return text
	}
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// moduleOf returns the closest directory with a go.mod, or "". The path can
// have a wildcard, or be one of a file.
func moduleOf(dir string) string { return closest(dir, "go.mod") }

// closest returns the directory itself or the first one above it with a file.
func closest(dir, name string) string {
	for filepath.IsAbs(dir) {
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func readSource(ctx context.Context, file string) ([]byte, error) {
	root, err := safefs.OpenRoot(filepath.Dir(file))
	if err != nil {
		return nil, err
	}
	data, _, err := safefs.ReadFile(ctx, root, filepath.Base(file), maxFileSize)
	return data, errors.Join(err, root.Close())
}

// mark reports whether a session is due for a reminder, and notes the time.
// The name of its file is a hash, and the file is empty.
func mark(dir, session string, now time.Time, wait time.Duration) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	due, err := markIn(root, session, now, wait)
	return due, errors.Join(err, root.Close())
}

// markIn uses one file for each period with the length of the shorter pause. Several
// calls of a session can run at the same time, and only one of them creates the
// file. It never changes later, so its removal cannot take a new mark away.
func markIn(root *os.Root, session string, now time.Time, wait time.Duration) (bool, error) {
	// The names do not depend on the pause of an agent, which can change
	// between two calls at the same time.
	name := func(back int64) string {
		return fmt.Sprintf("%s-%d", markName(session), now.UnixNano()/int64(usersPause)-back)
	}
	for back := range int64(wait/usersPause) + 2 {
		switch info, err := root.Lstat(name(back)); {
		case err == nil && now.Sub(info.ModTime()) < wait:
			return false, nil
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return false, err
		}
	}
	mark := name(0)
	file, err := root.OpenFile(mark, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := root.Chtimes(mark, now, now); err != nil {
		return false, err
	}
	return true, removeOld(root, now)
}

func markName(session string) string {
	sum := sha256.Sum256([]byte(session))
	return hex.EncodeToString(sum[:16])
}

// agent tells the agents of a session apart.
func (c call) agent() string { return c.Session + "\x00" + c.Agent }

// asksGoplsd reports whether an agent asks goplsd in this call.
func (c call) asksGoplsd(environment func(string) (string, bool)) bool {
	if c.Tool != "Bash" {
		return strings.HasPrefix(c.Tool, "mcp__")
	}
	return slices.ContainsFunc(parseShell(c.Input.Command, shell{dir: c.Dir, environment: environment}), func(command command) bool {
		name, arguments := program(&command)
		return strings.TrimSuffix(strings.ToLower(name), ".exe") == "goplsd" && len(arguments) != 0 && arguments[0].text == "query"
	})
}

// noteUse keeps the time of the last question to goplsd in an empty file.
func noteUse(dir, agent string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	name := markName(agent) + "-used"
	file, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		err = errors.Join(file.Close(), root.Chtimes(name, now, now))
	}
	return errors.Join(err, root.Close())
}

func usedLately(dir, agent string, now time.Time) bool {
	info, err := os.Lstat(filepath.Join(dir, markName(agent)+"-used"))
	return err == nil && now.Sub(info.ModTime()) < recentUse
}

func removeOld(root *os.Root, now time.Time) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < forget {
			continue
		}
		if err := root.Remove(entry.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
