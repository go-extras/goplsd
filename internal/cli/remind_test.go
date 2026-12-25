package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/reminder"
	"github.com/go-extras/goplsd/internal/version"
)

func remind(c *qt.C, input string, args ...string) (code int, stdout, stderr string) {
	var out, problems strings.Builder
	code = cli.RunContext(c.Context(), append([]string{"remind"}, args...), strings.NewReader(input), &out, &problems, version.Info{})
	return code, out.String(), problems.String()
}

func TestRemind(t *testing.T) {
	c := qt.New(t)
	home := c.TempDir()
	for _, name := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		c.Setenv(name, home)
	}
	project := c.TempDir()
	c.Setenv("CLAUDE_PROJECT_DIR", project)
	c.Assert(os.WriteFile(filepath.Join(project, "go.mod"), []byte("module example.com/app\n"), 0o600), qt.IsNil)
	call, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse", "session_id": "one", "cwd": project, "tool_name": "Bash",
		"tool_input": map[string]string{"command": "grep -rn 'func NewLease' ."},
	})
	c.Assert(err, qt.IsNil)

	code, stdout, stderr := remind(c, string(call))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Contains, "`goplsd query NewLease`")
	c.Assert(stderr, qt.Equals, "")
	code, stdout, stderr = remind(c, string(call))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout+stderr, qt.Equals, "")

	// The search tool of Claude Code has no shell line. The session can have
	// started elsewhere.
	c.Setenv("CLAUDE_PROJECT_DIR", home)
	call, err = json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse", "session_id": "two", "cwd": project, "tool_name": "Grep",
		"tool_input": map[string]string{"pattern": "func NewLease"},
	})
	c.Assert(err, qt.IsNil)
	code, stdout, _ = remind(c, string(call))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Contains, `{\"symbol\":\"NewLease\"}],\"dir\":`)
}

// The call as Codex 0.179.0 describes it. Codex has no variable for the
// directory of the session, so the reminder always names one.
func TestRemindCodex(t *testing.T) {
	c := qt.New(t)
	home := c.TempDir()
	for _, name := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		c.Setenv(name, home)
	}
	c.Setenv("CLAUDE_PROJECT_DIR", "")
	project := c.TempDir()
	c.Assert(os.WriteFile(filepath.Join(project, "go.mod"), []byte("module example.com/app\n"), 0o600), qt.IsNil)
	call, err := json.Marshal(map[string]any{
		"session_id": "01a2a9b0-715b-7ce0-bdef-2babd14743dd", "turn_id": "turn", "transcript_path": nil, "cwd": project,
		"hook_event_name": "PreToolUse", "model": "gpt", "permission_mode": "default",
		"tool_name": "Bash", "tool_input": map[string]string{"command": "rg -n 'func NewLease' ."}, "tool_use_id": "exec-1",
	})
	c.Assert(err, qt.IsNil)
	code, stdout, stderr := remind(c, string(call))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stderr, qt.Equals, "")
	var answer map[string]map[string]string
	c.Assert(json.Unmarshal([]byte(stdout), &answer), qt.IsNil)
	// Codex rejects an answer with fields that it does not know.
	c.Assert(answer, qt.HasLen, 1)
	c.Assert(answer["hookSpecificOutput"], qt.HasLen, 2)
	c.Assert(answer["hookSpecificOutput"]["hookEventName"], qt.Equals, "PreToolUse")
	dir, err := json.Marshal(project)
	c.Assert(err, qt.IsNil)
	c.Assert(answer["hookSpecificOutput"]["additionalContext"], qt.Contains, `go_query {"queries":[{"symbol":"NewLease"}],"dir":`+string(dir)+"}")
}

func TestRemindHelp(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, argument := range []string{"-h", "--help", "help"} {
		code, stdout, stderr := remind(c, "no call", argument)
		c.Assert(code, qt.Equals, 0)
		c.Assert(stdout, qt.Contains, "Usage: goplsd remind\n")
		c.Assert(stderr, qt.Equals, "")
	}
}

// Claude Code blocks the tool call if a hook exits with 2.
func TestRemindNeverBlocks(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, args := range [][]string{nil, {"--unknown"}} {
		code, stdout, stderr := remind(c, "no call", args...)
		c.Assert(code, qt.Equals, 1)
		c.Assert(stdout, qt.Equals, "")
		c.Assert(stderr, qt.Contains, "goplsd: ")
	}

	data := readPlugin(c, "hooks", "hooks.json")
	var plugin struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct{ Type, Command string }
		}
	}
	c.Assert(json.Unmarshal(data, &plugin), qt.IsNil)
	c.Assert(plugin.Hooks, qt.HasLen, 3)
	for _, event := range []string{"PreToolUse", "SessionStart", "SubagentStart"} {
		c.Assert(plugin.Hooks[event], qt.HasLen, 1, qt.Commentf(event))
		c.Assert(plugin.Hooks[event][0].Hooks, qt.HasLen, 1)
		// An older goplsd does not know the command and exits with 2.
		c.Assert(plugin.Hooks[event][0].Hooks[0].Command, qt.Equals, "goplsd remind 2>/dev/null || true")
	}
	matcher, err := regexp.Compile(plugin.Hooks["PreToolUse"][0].Matcher)
	c.Assert(err, qt.IsNil)
	for _, tool := range []string{"Bash", "Grep", "BashOutput", "Read", "mcp__goplsd__goplsd_contexts"} {
		c.Assert(matcher.MatchString(tool), qt.Equals, tool == "Bash" || tool == "Grep", qt.Commentf(tool))
	}
	for _, tool := range bridge.NativeTools() {
		c.Assert(matcher.MatchString("mcp__goplsd__"+tool.Name), qt.Equals, bridge.TakesDir(tool.Name), qt.Commentf(tool.Name))
	}
}

// The commands in the text for the start of an agent must work as they are.
func TestCommandsForTheStartOfAnAgent(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	project, err := filepath.EvalSymlinks(c.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(project, "go.mod"), []byte("module example.com/app\n"), 0o600), qt.IsNil)
	start, err := json.Marshal(map[string]string{"hook_event_name": "SessionStart", "session_id": "one", "cwd": project})
	c.Assert(err, qt.IsNil)
	introduction := func(directory string) string {
		var out strings.Builder
		c.Assert(reminder.Run(c.Context(), strings.NewReader(string(start)), &out, reminder.Session{
			Project: directory, Marks: c.TempDir(), Now: time.Now(),
			Load: func(context.Context, string) bool { return true },
		}), qt.IsNil)
		var answer struct {
			Output struct{ AdditionalContext string } `json:"hookSpecificOutput"`
		}
		c.Assert(json.Unmarshal([]byte(out.String()), &answer), qt.IsNil)
		return answer.Output.AdditionalContext
	}

	commands := regexp.MustCompile(`(?m)^goplsd (query [^(\n]*?) \(`).FindAllStringSubmatch(introduction(project), -1)
	c.Assert(commands, qt.HasLen, 8)
	for _, command := range commands {
		var out, problems strings.Builder
		args := append([]string{"query", "--runtime-dir", filepath.Join(project, "none"), "-C", project}, strings.Fields(command[1])[1:]...)
		cli.RunContext(c.Context(), args, strings.NewReader(""), &out, &problems, version.Info{})
		// The arguments are fine, and only the service or the repository is missing.
		c.Assert(problems.String(), qt.Matches, `goplsd: (goplsd is not running|git: fatal: not a git repository).*\n`, qt.Commentf(command[1]))
	}

	call := regexp.MustCompile(`(?m)^\{.*\}$`).FindString(introduction(""))
	decoder := json.NewDecoder(strings.NewReader(call))
	decoder.DisallowUnknownFields()
	var query struct {
		Queries []struct {
			Symbol, Search, File string
			Show                 []string
		}
	}
	c.Assert(decoder.Decode(&query), qt.IsNil)
	c.Assert(query.Queries, qt.HasLen, 6)
}

func readPlugin(c *qt.C, elements ...string) []byte {
	// #nosec G304 -- Reads a file of the plugin in this repository.
	data, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "integrations", "claude-code", "goplsd"}, elements...)...))
	c.Assert(err, qt.IsNil)
	return data
}

// The plugin starts goplsd from PATH with arguments that this version knows.
func TestPluginServers(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	type server struct {
		Command             string            `json:"command"`
		Args                []string          `json:"args"`
		ExtensionToLanguage map[string]string `json:"extensionToLanguage"`
	}
	var tools struct {
		Servers map[string]server `json:"mcpServers"`
	}
	c.Assert(json.Unmarshal(readPlugin(c, ".mcp.json"), &tools), qt.IsNil)
	var languages map[string]server
	c.Assert(json.Unmarshal(readPlugin(c, ".lsp.json"), &languages), qt.IsNil)
	c.Assert(languages["go"].ExtensionToLanguage, qt.DeepEquals, map[string]string{".go": "go"})
	for command, s := range map[string]server{"mcp": tools.Servers["goplsd"], "lsp": languages["go"]} {
		c.Assert(s.Command, qt.Equals, "goplsd")
		c.Assert(s.Args, qt.Not(qt.HasLen), 0)
		c.Assert(s.Args[0], qt.Equals, command)
		var out, problems strings.Builder
		cli.RunContext(c.Context(), append(slices.Clone(s.Args), "--help"), strings.NewReader(""), &out, &problems, version.Info{})
		c.Assert(problems.String(), qt.Equals, "", qt.Commentf(command)) // An unknown flag before --help is an error.
		c.Assert(out.String(), qt.Contains, "Usage: goplsd "+command)
	}

	var marketplace struct {
		Plugins []struct{ Name, Source string }
	}
	// #nosec G304 -- Reads the marketplace of this repository.
	data, err := os.ReadFile(filepath.Join("..", "..", ".claude-plugin", "marketplace.json"))
	c.Assert(err, qt.IsNil)
	c.Assert(json.Unmarshal(data, &marketplace), qt.IsNil)
	c.Assert(marketplace.Plugins, qt.HasLen, 1)
	c.Assert(marketplace.Plugins[0].Source, qt.Equals, "./integrations/claude-code/goplsd")
	var manifest struct{ Name, Version, License string }
	c.Assert(json.Unmarshal(readPlugin(c, ".claude-plugin", "plugin.json"), &manifest), qt.IsNil)
	c.Assert(manifest.Name, qt.Equals, marketplace.Plugins[0].Name)
	c.Assert(manifest.Version, qt.Not(qt.Equals), "")
	c.Assert(manifest.License, qt.Equals, "MIT")
}
