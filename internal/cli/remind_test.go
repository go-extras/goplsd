package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/cli"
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
	c.Assert(stdout, qt.Contains, `go_symbol_source {\"symbols\":[\"NewLease\"]}`)
	c.Assert(stderr, qt.Equals, "")
	code, stdout, stderr = remind(c, string(call))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout+stderr, qt.Equals, "")

	c.Setenv("CLAUDE_PROJECT_DIR", home)
	code, stdout, _ = remind(c, strings.Replace(string(call), `"one"`, `"two"`, 1))
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Contains, `\"symbols\":[\"NewLease\"],\"dir\":`)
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

	// #nosec G304 -- Reads the hook of the plugin in this repository.
	data, err := os.ReadFile(filepath.Join("..", "..", "integrations", "claude-code", "goplsd-reminder", "hooks", "hooks.json"))
	c.Assert(err, qt.IsNil)
	var plugin struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct{ Type, Command string }
		}
	}
	c.Assert(json.Unmarshal(data, &plugin), qt.IsNil)
	c.Assert(plugin.Hooks, qt.HasLen, 1)
	c.Assert(plugin.Hooks["PreToolUse"], qt.HasLen, 1)
	c.Assert(plugin.Hooks["PreToolUse"][0].Hooks, qt.HasLen, 1)
	matcher, err := regexp.Compile(plugin.Hooks["PreToolUse"][0].Matcher)
	c.Assert(err, qt.IsNil)
	for _, tool := range []string{"Bash", "Grep", "BashOutput", "Read", "mcp__goplsd__goplsd_contexts"} {
		c.Assert(matcher.MatchString(tool), qt.Equals, tool == "Bash" || tool == "Grep", qt.Commentf(tool))
	}
	for _, tool := range bridge.NativeTools() {
		c.Assert(matcher.MatchString("mcp__goplsd__"+tool.Name), qt.Equals, bridge.TakesDir(tool.Name), qt.Commentf(tool.Name))
	}
	// An older goplsd does not know the command and exits with 2.
	c.Assert(plugin.Hooks["PreToolUse"][0].Hooks[0].Command, qt.Equals, "goplsd remind 2>/dev/null || true")
}
