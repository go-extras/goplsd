package reminder_test

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/reminder"
)

// contextFor returns the text for a shell command of an agent.
func contextFor(c *qt.C, marks, cwd, turn, command string, now time.Time) string {
	data, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "session_id": "one", "turn_id": turn, "cwd": cwd, "tool_name": "Bash", "tool_input": toolInput{"command": command}})
	c.Assert(err, qt.IsNil)
	var out strings.Builder
	c.Assert(reminder.Run(c.Context(), strings.NewReader(string(data)), &out, reminder.Session{Project: cwd, Marks: marks, Now: now, Environment: environment(cwd)}), qt.IsNil)
	if out.Len() == 0 {
		return ""
	}
	var answer struct {
		Output struct{ AdditionalContext string } `json:"hookSpecificOutput"`
	}
	c.Assert(json.Unmarshal([]byte(out.String()), &answer), qt.IsNil)
	return answer.Output.AdditionalContext
}

func TestReminderOfAChange(t *testing.T) {
	t.Parallel()
	parent := project(qt.New(t))
	app := filepath.Join(parent, "app")
	for _, test := range []struct{ command, want string }{
		{"git diff", "goplsd query --changed HEAD"},
		{"git diff origin/master", "goplsd query --changed origin/master"},
		{"git diff origin/master...HEAD | head -200", "goplsd query --changed origin/master...HEAD"},
		{"git --no-pager diff -M -U10 --no-color main HEAD -- lease", "goplsd query --changed main lease"},
		{"git diff v1 v2", "goplsd query --changed v1..v2"},
		{"git diff HEAD~1 lease/lease.go", "goplsd query --changed HEAD~1 lease/lease.go"},
		{"git diff main -- '*.go' lease/gone.go", "goplsd query --changed main '*.go' lease/gone.go"},
		{"git diff main -- . ':!docs'", "goplsd query --changed main . ':!docs'"},
		{"git status && git diff lease | cat", "goplsd query --changed HEAD lease"},
		{"git -C ../other diff main", "goplsd query -C " + filepath.ToSlash(filepath.Join(parent, "other")) + " --changed main"},
		{"cd ../other && git diff main", "goplsd query -C " + filepath.ToSlash(filepath.Join(parent, "other")) + " --changed main"},
		{"cd .. && git diff main -- app/lease", "goplsd query -C " + filepath.ToSlash(parent) + " --changed main app/lease"},
		{"git diff --stat main; git diff main", "goplsd query --changed main"},

		{"git diff --src-prefix old/ --anchored text main -- lease", "goplsd query --changed main lease"},
		{"git diff --relative main", "goplsd query --changed main ."},
		{"git -C lease diff --relative", "goplsd query -C " + filepath.ToSlash(filepath.Join(app, "lease")) + " --changed HEAD ."},
		{"git diff --relative --no-relative main", "goplsd query --changed main"},

		{"git diff --relative main -- lease", ""},
		{"git diff --relative=lease main", ""},
		{"git diff --diff-filter=A main", ""},
		{"git diff -R main", ""},
		{"git diff --stat main", ""},
		{"git diff --name-only main", ""},
		{"git diff --cached", ""},
		{"git diff --no-index a.go b.go", ""},
		{"git diff -S Lease main", ""},
		{"git diff $BASE", ""},
		{"git diff main -- $FILES", ""},
		{"git diff main -- README.md go.mod", ""},
		{"git diff a b c", ""},
		{"git diff main..x y", ""},
		{"git diff main -- 1.go 2.go 3.go 4.go 5.go 6.go 7.go 8.go 9.go", ""},
		{"cd ../scripts && git diff", ""},
		{"git log -p", ""},
		{"git", ""},
	} {
		t.Run(test.command, func(t *testing.T) {
			c := qt.New(t)
			text := contextFor(c, t.TempDir(), app, "", test.command, time.Now())
			if test.want == "" {
				c.Assert(text, qt.Equals, "")
				return
			}
			c.Assert(text, qt.Matches, "This shell command lists the Go declarations that have changed .*: `"+regexp.QuoteMeta(test.want)+"`. Add --source for their complete source, or --refs for all their uses.")
		})
	}
}

// The command can compare more than the diff, and the reminder says so.
func TestReminderOfAChangeNamesWhatItCompares(t *testing.T) {
	t.Parallel()
	app := filepath.Join(project(qt.New(t)), "app")
	for command, want := range map[string]string{
		"git diff":               "since HEAD, with all that is not committed",
		"git diff HEAD":          "since HEAD, with all that is not committed",
		"git diff HEAD~1 HEAD":   "since the last commit in common with HEAD~1, with all that is not committed",
		"git diff main":          "since the last commit in common with main, with all that is not committed",
		"git diff main...HEAD":   "since the last commit in common with main, with all that is not committed",
		"git diff v1 v2":         "up to v2 since the last commit in common with v1",
		"git diff ..origin/main": "up to origin/main since HEAD",
	} {
		t.Run(command, func(t *testing.T) {
			c := qt.New(t)
			c.Assert(contextFor(c, t.TempDir(), app, "", command, time.Now()), qt.Contains, " have changed "+want+": `goplsd query --changed ")
		})
	}
}

// The reminder of a diff does not use up the pause of the other one.
func TestReminderOfAChangeHasItsOwnPause(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app, marks, now := filepath.Join(project(c), "app"), t.TempDir(), time.Now()
	text := func(turn, command string, after time.Duration) string {
		return contextFor(c, marks, app, turn, command, now.Add(after))
	}
	c.Assert(text("", "git diff main", 0), qt.Contains, "--changed main")
	c.Assert(text("", "git diff main", time.Minute), qt.Equals, "")
	c.Assert(text("", "grep -rn 'func NewLease' .", time.Minute), qt.Contains, "goplsd query NewLease")
	c.Assert(text("", "git diff main; grep -rn 'func NewLease' .", 12*time.Minute), qt.Contains, "goplsd query NewLease")
	c.Assert(text("", "git diff main; grep -rn 'func NewLease' .", 13*time.Minute), qt.Contains, "--changed main")
	c.Assert(text("", "git diff main; grep -rn 'func NewLease' .", 14*time.Minute), qt.Equals, "")
	// The sandbox of Codex keeps its shell away from the service.
	c.Assert(text("one", "git diff main", 25*time.Minute), qt.Matches, ".*`goplsd query --changed main`. Add --source for their complete source.")
}
