// Package reminder names the goplsd call that answers what an agent is about
// to search in Go files with a shell command.
//
// It runs as a hook of an agent before a tool call. It only adds a text to the
// call. It never blocks, changes or approves one, and it keeps no commands.
package reminder

import (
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
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	event = "PreToolUse"
	// pause is the time without a reminder after one. An agent that prefers
	// its own way must not read the same text at every command.
	pause = 10 * time.Minute
	// forget is the age at which the mark of a session is removed.
	forget   = 24 * time.Hour
	maxInput = 1 << 20
)

// call is what Claude Code tells a hook about a tool call.
type call struct {
	Event   string `json:"hook_event_name"`
	Session string `json:"session_id"`
	Agent   string `json:"agent_id"`
	Dir     string `json:"cwd"`
	Tool    string `json:"tool_name"`
	Input   struct {
		Command string `json:"command"`
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Type    string `json:"type"`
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
	Now     time.Time
}

// Run reads one tool call and writes a reminder if goplsd has a call for it.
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
	if c.Event != event {
		return nil
	}
	text := remind(ctx, c, s.Project)
	if text == "" {
		return nil
	}
	due, err := mark(s.Marks, c.Session+"\x00"+c.Agent, s.Now)
	if err != nil || !due {
		return err
	}
	return json.NewEncoder(stdout).Encode(answer{output{Event: event, Context: text}})
}

func remind(ctx context.Context, c call, project string) string {
	var lookups []lookup
	switch c.Tool {
	case "Bash":
		lookups = find(ctx, c.Input.Command, c.Dir)
	case "Grep":
		lookups = grepTool(c)
	}
	for _, l := range lookups {
		if arguments := l.arguments(project); arguments != "" {
			return "goplsd can answer this without a text search: " + l.tool + " " + arguments + ". It knows types, scopes and build tags."
		}
	}
	return ""
}

// grepTool handles the search tool of Claude Code. It uses ripgrep.
func grepTool(c call) []lookup {
	var arguments []word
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
	if l, ok := grepLookup("rg", arguments, c.Dir); ok {
		return []lookup{l}
	}
	return nil
}

// arguments returns the input of the goplsd call, or "" if the files do not
// belong to a Go module.
func (l lookup) arguments(project string) string {
	at := l.dir
	if l.file != "" {
		at = filepath.Dir(l.file)
	}
	module := moduleOf(at)
	if module == "" {
		return ""
	}
	input := struct {
		Symbols []string `json:"symbols,omitempty"`
		Symbol  string   `json:"symbol,omitempty"`
		File    string   `json:"file,omitempty"`
		Dir     string   `json:"dir,omitempty"`
	}{File: l.file}
	if l.tool == usesTool {
		input.Symbol = strings.Join(l.symbols, "|")
	} else {
		input.Symbols = l.symbols
	}
	if l.file == "" && module != moduleOf(project) { // A file already selects its project.
		input.Dir = module
	}
	data, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return string(data)
}

// moduleOf returns the closest directory with a go.mod, or "". The path can
// have a wildcard, or be one of a file.
func moduleOf(dir string) string {
	for filepath.IsAbs(dir) {
		if info, err := os.Lstat(filepath.Join(dir, "go.mod")); err == nil && info.Mode().IsRegular() {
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
func mark(dir, session string, now time.Time) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, err
	}
	due, err := markIn(root, session, now)
	return due, errors.Join(err, root.Close())
}

// markIn uses one file for each period with the length of the pause. Several
// calls of a session can run at the same time, and only one of them creates the
// file. It never changes later, so its removal cannot take a new mark away.
func markIn(root *os.Root, session string, now time.Time) (bool, error) {
	sum := sha256.Sum256([]byte(session))
	period := now.UnixNano() / int64(pause)
	name := func(period int64) string { return hex.EncodeToString(sum[:16]) + "-" + strconv.FormatInt(period, 10) }
	switch info, err := root.Lstat(name(period - 1)); {
	case err == nil && now.Sub(info.ModTime()) < pause:
		return false, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	file, err := root.OpenFile(name(period), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := root.Chtimes(name(period), now, now); err != nil {
		return false, err
	}
	return true, removeOld(root, now)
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
