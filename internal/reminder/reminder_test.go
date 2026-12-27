package reminder_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/reminder"
)

const leaseFile = `package lease

import "sync"

type Lease struct {
	mu sync.Mutex
}

// Release ends the lease.
func (l *Lease) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
}

type Pool[T any] struct{ items []T }

func (p *Pool[T]) Take() (item T) {
	return item
}

func one() {}
func two() {}
func three() {}
`

// project has two modules and a directory without one.
func project(c *qt.C) string {
	dir := c.TempDir()
	for name, content := range map[string]string{
		"app/go.mod":           "module example.com/app\n",
		"app/lease/lease.go":   leaseFile,
		"app/lease/broken.go":  "package lease\n\nfunc Half() {\n",
		"app/-flag.go":         "package app\n",
		"other/go.mod":         "module example.com/other\n",
		"other/other.go":       "package other\n",
		"scripts/generated.go": "package scripts\n",
	} {
		file := filepath.Join(dir, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(file), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(file, []byte(content), 0o600), qt.IsNil)
	}
	return dir
}

type toolInput map[string]string

// codex is the shell of Codex, which has the same name as the one of Claude Code.
const codex = "Bash of Codex"

// environment has the variables that a test uses. The other ones are unknown.
func environment(project string) func(string) (string, bool) {
	variables := map[string]string{
		"WORK": filepath.Dir(project), "HOME": filepath.Dir(project), "SLASH": filepath.Dir(project) + "/", "NAME": "NewLease", "TWO": "lease other",
	}
	return func(name string) (string, bool) {
		value, ok := variables[name]
		return value, ok
	}
}

func run(c *qt.C, marks, session, cwd, tool string, input toolInput, now time.Time) string {
	return runFrom(c, cwd, marks, session, cwd, tool, input, now)
}

func runFrom(c *qt.C, project, marks, session, cwd, tool string, input toolInput, now time.Time) string {
	call := map[string]any{"hook_event_name": "PreToolUse", "session_id": session, "cwd": cwd, "tool_name": tool, "tool_input": input}
	if tool == codex {
		call["tool_name"], call["turn_id"] = "Bash", "one"
	}
	data, err := json.Marshal(call)
	c.Assert(err, qt.IsNil)
	var out strings.Builder
	c.Assert(reminder.Run(c.Context(), strings.NewReader(string(data)), &out, reminder.Session{Project: project, Marks: marks, Now: now, Environment: environment(project)}), qt.IsNil)
	if out.Len() == 0 {
		return ""
	}
	var answer struct {
		Output map[string]string `json:"hookSpecificOutput"`
	}
	decoder := json.NewDecoder(strings.NewReader(out.String()))
	decoder.DisallowUnknownFields()
	c.Assert(decoder.Decode(&answer), qt.IsNil)
	c.Assert(answer.Output, qt.HasLen, 2) // in particular no permissionDecision
	c.Assert(answer.Output["hookEventName"], qt.Equals, "PreToolUse")
	if tool == "Bash" {
		match := regexp.MustCompile("^This shell command (.*): `(.*)`\\.(.*)$").FindStringSubmatch(answer.Output["additionalContext"])
		c.Assert(match, qt.HasLen, 4, qt.Commentf(answer.Output["additionalContext"]))
		if strings.HasPrefix(match[2], "goplsd query --search ") {
			c.Assert(match[1]+match[3], qt.Equals, "finds declarations by a part of their name")
		} else {
			c.Assert(match[1]+match[3], qt.Equals, "answers it without a text search It knows types, scopes and build tags.")
		}
		return match[2]
	}
	if text, found := strings.CutPrefix(answer.Output["additionalContext"], "goplsd finds declarations by a part of their name: "); found {
		c.Assert(text, qt.Matches, `go_query \{"queries":\[\{"search":.*\.`)
		return strings.TrimSuffix(text, ".")
	}
	text, found := strings.CutPrefix(answer.Output["additionalContext"], "goplsd can answer this without a text search: ")
	c.Assert(found, qt.IsTrue)
	text, found = strings.CutSuffix(text, ". It knows types, scopes and build tags.")
	c.Assert(found, qt.IsTrue)
	return text
}

func TestShellCommands(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := project(c)
	app := filepath.Join(dir, "app")
	places := strings.NewReplacer("OTHER", filepath.ToSlash(filepath.Join(dir, "other")), "APP", filepath.ToSlash(app))
	tests := []struct{ name, command, want string }{
		{"method", `grep -rn "func (l \*Lease) Release" --include='*.go' . -A20`, `goplsd query Lease.Release`},
		{"method with an extended pattern", `grep -rnE 'func \(l \*?Lease\) Release\(' lease/`, `goplsd query Lease.Release`},
		{"method with escapes", `rg -n 'func \(l \*Lease\) Release\(' -A 20`, `goplsd query Lease.Release`},
		{"method of any type", `grep -rn 'func (.*) Release(' .`, `goplsd query Release`},
		{"part of a function name", `rg -n 'func .*Lease|func.*[Pp]ool' lease`, ""},
		{"parts of function names", `rg -n '^func .*Lease|func \(.*Release|func \(p \*Pool\[T\]\) Take\(' lease`, `goplsd query --search Lease Release Pool.Take`},
		{"part of a function name with a basic pattern", `grep -rn 'func .*Lease.*' .`, `goplsd query --search Lease`},
		{"part of a function name in all Go files", `rg -n 'func .*Lease' -g '*.go'`, `goplsd query --search Lease`},
		{"part of a function name in some files", `rg -n 'func .*Lease' -g '*_test.go'`, ""},
		{"part of a function name without some files", `rg -n 'func .*Lease' -g '!vendor/**'`, ""},
		{"part of a function name in a file", `rg -n 'func .*Lease' lease/lease.go`, `goplsd query lease/lease.go`},
		{"part of a function name and a use", `rg -n 'func .*Lease|NewLease\(' lease -g '*.go'`, ""},
		{"a text that looks like a pattern", `grep -rnF 'func .*Lease' .`, ""},
		{"part of a function name and all types", `rg -n '^type |func .*Lease' lease -g '*.go'`, ""},
		{"any method with a name", `rg -n 'func .*Release\(' lease`, `goplsd query Release`},
		{"end of the receiver", `grep -rn ') Release(' --include=*.go .`, `goplsd query Release`},
		{"method of a generic type", `grep -n 'func (p \*Pool\[T\]) Take' lease/lease.go`, `goplsd query lease/lease.go:Pool.Take`},
		{"function in all files", `grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"function of Go or Swift", `grep -rn "func open" --include=*.swift .`, ""},
		{"several declarations", `git grep -n 'type Lease struct\|^func NewLease(' -- '*.go'`, `goplsd query Lease NewLease`},
		{"type without Go files", `grep -rn 'type Lease' .`, ""},
		{"type of another language", `rg -t ts '^type Lease\b'`, ""},
		{"function of another language", `rg -t swift 'func newLease'`, ""},
		{"without some files", `rg 'func NewLease' -g '!*.md'`, `goplsd query NewLease`},
		{"type in Go files", `rg -t go '^type Lease\b'`, `goplsd query Lease`},
		{"constant", `grep -rn 'const maxLeases = ' --include='*.go' .`, `goplsd query maxLeases`},
		{"declarations of a file", `grep -n '^func ' lease/lease.go`, `goplsd query lease/lease.go`},
		{"declarations of a file with errors", `grep -n '^func ' lease/lease.go 2>/dev/null`, `goplsd query lease/lease.go`},
		{"declarations of several kinds", `grep -nE '^(func|type|var) ' lease/lease.go`, `goplsd query lease/lease.go`},
		{"declarations of several kinds with a basic pattern", `grep -n '^\(func\|type\) ' lease/lease.go`, `goplsd query lease/lease.go`},
		{"tests of a file", `grep -n '^func Test' lease/lease_test.go | head`, `goplsd query lease/lease_test.go`},
		{"tests and benchmarks of a file", `grep -n 'func Test\|func Benchmark' lease/lease_test.go`, `goplsd query lease/lease_test.go`},
		{"tests of all files", `grep -rn '^func Test' lease`, ""},
		{"function Example", `grep -rnF 'func Example(' --include='*.go' lease`, `goplsd query Example`},
		{"function Example as a word", `grep -rn 'func Example\b' lease`, `goplsd query Example`},
		{"one test", `grep -rn '^func TestLease' lease`, `goplsd query TestLease`},
		{"declarations and a use", `grep -n '^func \|NewLease(' lease/lease.go`, ""},
		{"declarations of all files", `grep -rn '^func ' --include='*.go' .`, ""},
		{"one of two names", `grep -rnE 'func (New|Open)Lease' .`, ""},
		{"prefix of names", `grep -n '^func with[A-Z]*(' lease/lease.go`, ""},
		{"uses", `grep -rn "NewLease(" --include="*.go" . | grep -v _test`, `goplsd query --refs NewLease`},
		{"uses of several names", `grep -rnwE '\bNewLease\b|Lease\.Release\(|NewLease' --include=*.go internal cmd`, `goplsd query --refs NewLease Lease.Release`},
		{"uses and a declaration", `grep -rn 'func NewLease\|newPool(' --include=*.go .`, `goplsd query --refs NewLease newPool`},
		{"several patterns", `grep -rn -e NewLease -e newPool --include=*.go .`, `goplsd query --refs NewLease newPool`},
		{"eleven names", `grep -rnE 'aOne|aTwo|aThree|aFour|aFive|aSix|aSeven|aEight|aNine|aTen|aEleven' --include=*.go .`, `goplsd query --refs aOne aTwo aThree aFour aFive aSix aSeven aEight aNine aTen`},
		{"uses in one file", `grep -n "NewLease(" lease/lease.go`, ""},
		{"uses in unknown files", `grep -rn "NewLease(" .`, ""},
		{"text", `grep -rn "lease expired" --include=*.go .`, ""},
		{"short name", `grep -rn "New(" --include=*.go .`, ""},
		{"name of another style", `grep -rn "Max_leases" --include=*.go .`, ""},
		{"word", `grep -rn "lease" --include=*.go .`, ""},
		{"constant of another language", `grep -rn "MAX_LEASES" --include=*.go .`, ""},
		{"name and text", `grep -rnE "NewLease|lease expired" --include=*.go .`, ""},
		{"inverted", `grep -v "NewLease" lease/lease.go`, ""},
		{"inverted in Go files", `grep -rnv NewLease --include=*.go .`, ""},
		{"fixed text", `grep -rnF 'func NewLease(' --include=*.go .`, `goplsd query NewLease`},
		{"fixed text with an operator", `fgrep -rn 'NewLease|newPool' --include=*.go .`, ""},
		{"other files", `grep -rn "func NewLease" docs/*.md`, ""},
		{"Go and other files", `grep -rn "func NewLease" README.md lease/lease.go`, `goplsd query NewLease`},
		{"filter", `go test ./... 2>&1 | grep "func NewLease"`, ""},
		{"after a pipe and another command", `ls | wc -l; grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"with a filter", `grep -rn "func NewLease" . 2>/dev/null | head -5`, `goplsd query NewLease`},
		{"variable as the pattern", `grep -rn "func $name(" --include=*.go .`, ""},
		{"variable as the directory", `grep -rn "func NewLease" $dir`, ""},
		{"in a loop", "for d in a b; do\n  grep -rn 'func NewLease' .\ndone", `goplsd query NewLease`},
		{"with an assignment", `LC_ALL=C grep -rn 'func NewLease' .`, `goplsd query NewLease`},
		{"in a comment", "true # first; grep -rn 'func NewLease' .", ""},
		{"after a comment", "true # first\ngrep -rn 'func NewLease' .", `goplsd query NewLease`},
		{"in a document", "cat > notes <<'EOF'\ngrep -rn 'func NewLease' .\nEOF", ""},
		{"after a document", "cat > notes <<EOF\ntext\nEOF\ngrep -rn 'func NewLease' .", `goplsd query NewLease`},
		{"in a text", `echo "grep -rn 'func NewLease' ."`, ""},
		{"in another module", `cd ../other && grep -rn "func NewLease" .`, `goplsd query -C OTHER NewLease`},
		{"in another module by path", `grep -rn "func NewLease" ` + filepath.ToSlash(filepath.Join(dir, "other")), `goplsd query -C OTHER NewLease`},
		{"with git in another module", `git -C ../other grep -n "func NewLease"`, `goplsd query -C OTHER NewLease`},
		{"in another module by a relative path", `grep -rn "func NewLease" ../other`, `goplsd query -C OTHER NewLease`},
		{"in another module by a wildcard", `grep -n "func NewLease" ../other/*.go`, `goplsd query -C OTHER NewLease`},
		{"in two directories of a module", `rg -t go NewLease lease .`, `goplsd query --refs NewLease`},
		{"in two modules", `rg -t go NewLease . ../other`, ""},
		{"in a module and outside", `rg -t go NewLease . ../scripts`, ""},
		{"by a relative path in an unknown directory", `cd "$dir" && grep -rn "func NewLease" ../other`, ""},
		{"after a subshell", `(cd ../other && true); grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"in a subshell", `(cd ../other; grep -rn "func NewLease" .)`, `goplsd query -C OTHER NewLease`},
		{"after a subshell in a subshell", `(cd ../other; (true); true); grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"after a background command in a subshell", `cd ../other && (true & grep -rn "func NewLease" .)`, `goplsd query -C OTHER NewLease`},
		{"after a subshell in the background", `cd ../other && (true) & grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"after a background command", `cd ../other && true & grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"after a background command in another directory", `cd ../other; true & grep -rn "func NewLease" .`, `goplsd query -C OTHER NewLease`},
		{"after a redirected change of the directory", `cd ../other &>/dev/null; grep -rn "func NewLease" .`, `goplsd query -C OTHER NewLease`},
		{"after an end without a start", `true ); cd ../other; grep -rn "func NewLease" .`, `goplsd query -C OTHER NewLease`},
		{"redirected input", `grep -n "func NewLease" < README.md`, ""},
		{"text as input", `grep -n "func NewLease" <<< "$text"`, ""},
		{"document as input", "grep -n 'func NewLease' <<EOF\nfunc NewLease\nEOF", ""},
		{"after redirected input", `wc -l < README.md; grep -rn "func NewLease" .`, `goplsd query NewLease`},
		{"patterns of a file", `rg -f patterns.txt -t go NewLease`, ""},
		{"patterns of a file without a space", `grep -rnfpatterns.txt --include=*.go NewLease`, ""},
		{"patterns of a file with a long option", `rg --file patterns.txt -t go NewLease`, ""},
		{"patterns of a file with a sign", `rg --file=patterns.txt -t go NewLease`, ""},
		{"names of files", `rg --files -t go NewLease`, ""},
		{"after a document with an indented line", "cat > notes <<EOF\n\tEOF\ngrep -rn 'func NewLease' .\nEOF", ""},
		{"after an indented document", "cat > notes <<-EOF\n\ttext\n\tEOF\ngrep -rn 'func NewLease' .", `goplsd query NewLease`},
		{"lines of a file outside a module", `sed -n '3,4p' ../scripts/tool.go`, ""},
		{"in an unknown directory", `cd "$dir" && grep -rn "func NewLease" .`, ""},
		{"outside a module", `cd ../scripts && grep -rn "func NewLease" .`, ""},
		{"lines of a method", `sed -n '10,13p' lease/lease.go`, `goplsd query lease/lease.go:10-13`},
		{"lines without quotes", `sed -n 17,19p lease/lease.go`, `goplsd query lease/lease.go:17-19`},
		{"lines of several declarations", `sed -n '15,30p' lease/lease.go`, `goplsd query lease/lease.go:15-30`},
		{"many lines", `sed -n '5,205p' lease/lease.go`, ""},
		{"first lines", `sed -n '1,13p' lease/lease.go`, ""},
		{"lines in the wrong order", `sed -n '13,10p' lease/lease.go`, ""},
		{"lines without a declaration", `sed -n '2,4p' lease/lease.go`, ""},
		{"lines of a broken file", `sed -n '3,4p' lease/broken.go`, `goplsd query lease/broken.go:3-4`},
		{"file like a flag", `grep -n '^func ' -- ./-flag.go`, `goplsd query ./-flag.go`},
		{"lines of a missing file", `sed -n '3,4p' lease/absent.go`, ""},
		{"edit", `sed -i '' 's/a/b/' lease/lease.go`, ""},
		{"other command", `go build ./...`, ""},
		{"nothing", ``, ""},
		{"open quote", `grep -rn "func NewLease`, `goplsd query NewLease`},
		{"only a program", `grep`, ""},
		{"all look-ups of a line", `grep -rn "lease expired" .; grep -rn "func NewLease" .; sed -n '10,13p' lease/lease.go; grep -n '^func ' lease/lease.go; rg -t go newPool lease; rg 'func .*Lease'; grep -rn "func NewLease" .`,
			`goplsd query NewLease lease/lease.go:10-13 lease/lease.go --refs newPool --search Lease`},
		{"look-ups in two modules", `grep -rn "func NewLease" ../other; grep -rn "func newPool" .; grep -n '^func ' lease/lease.go`,
			`goplsd query -C OTHER NewLease APP/lease/lease.go`},
		{"several look-ups in another module", `cd ../other; grep -rn "func NewLease" .; rg -t go newPool`, `goplsd query -C OTHER NewLease --refs newPool`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(run(c, c.TempDir(), "session", app, "Bash", toolInput{"command": test.command}, time.Now()), qt.Equals, places.Replace(test.want))
		})
	}
}

// Agents name the directory of their work once and use it in each command.
func TestVariables(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := project(c)
	app := filepath.Join(dir, "app")
	const here = "goplsd query NewLease"
	there := "goplsd query -C " + filepath.ToSlash(filepath.Join(dir, "other")) + " NewLease"
	const search = `grep -rn "func NewLease" `
	tests := []struct{ name, command, want string }{
		{"of the environment", `cd $WORK/other && ` + search + `.`, there},
		{"in quotes", `cd "$WORK/other" && ` + search + `.`, there},
		{"in braces", `cd ${WORK}/other && ` + search + `.`, there},
		{"without the last slash", `cd "${SLASH%/}/other" && ` + search + `.`, there},
		{"in single quotes", `grep -rn 'func $NAME(' .`, ""},
		{"home directory", `cd ~/other && ` + search + `.`, there},
		{"home directory of a user", `cd ~someone/other && ` + search + `.`, ""},
		{"of the line", `D=../other; ` + search + `$D`, there},
		{"on a line of its own", "D=../other\n" + search + "$D", there},
		{"from another one", `T=$WORK/other; cd $T; ` + search + `.`, there},
		{"exported", `export D=../other; ` + search + `"$D"`, there},
		{"two at once", `A=1 D=../other; ` + search + `$D`, there},
		{"after a condition", `[ -d x ] && D=../other; ` + search + `$D`, ""},
		{"in the list of a condition", `[ -d x ] && D=../other && ` + search + `$D`, there},
		{"in the other part of a condition", `[ -d x ] && D=../other || ` + search + `$D`, ""},
		{"skipped", `D=lease; false && D=../other; ` + search + `$D`, ""},
		{"after or", `D=lease; true || D=../other && ` + search + `$D`, ""},
		{"directory after a condition", `[ -d ../other ] && cd ../other; ` + search + `.`, ""},
		{"directory or an exit", `cd ../other || exit 1; ` + search + `.`, there},
		{"one of two directories", `cd ../other || cd ../scripts; ` + search + `.`, ""},
		{"after an output", `echo start && D=../other; ` + search + `$D`, there},
		{"in a branch", `if true; then D=../other; ` + search + `$D; fi`, there},
		{"after a branch", `D=lease; if true; then D=../other; fi; ` + search + `$D`, ""},
		{"in the other branch", `if false; then D=../other; else ` + search + `$D; fi`, ""},
		{"after an unchanged branch", `D=../other; if true; then echo; fi; ` + search + `$D`, there},
		{"after a loop", `for i in 1 2; do D=../other; done; ` + search + `$D`, ""},
		{"after nested blocks", `if true; then { D=../other; }; fi; ` + search + `$D`, ""},
		{"in a case", `D=lease; case $1 in a) D=../other;; b) ` + search + `$D;; esac`, ""},
		{"after a case", `D=../other; case $1 in a) echo;; esac; ` + search + `$D`, there},
		{"in the background", `D=../other; true && D=lease & ` + search + `$D`, there},
		{"from redirected input", `D=../other; read -r D <<< lease; ` + search + `$D`, ""},
		{"with redirected input", `D=../other </dev/null; ` + search + `$D`, there},
		{"working directory", `cd ../other; ` + search + `"$PWD"`, there},
		{"unknown working directory", `cd "$(git rev-parse --show-toplevel)"; ` + search + `"$PWD"`, ""},
		{"previous directory", `cd ../other; ` + search + `"$OLDPWD"`, ""},
		{"with pushd", `pushd ../other; ` + search + `.`, there},
		{"after popd", `pushd ../other; popd; ` + search + `.`, ""},
		{"from the same command", `A=lease; A=../other D=$A; ` + search + `$D`, there},
		{"from the command before", `A=../other; A=lease ` + search + `$A`, there},
		{"home directory in a value", `D=~/other; ` + search + `$D`, there},
		{"home directory of a user in a value", `D=~someone/other; ` + search + `$D`, ""},
		{"quoted home directory in a value", `D='~/other'; ` + search + `$D`, here},
		{"exported with an option", `D=lease; declare -x D=../other; ` + search + `$D`, there},
		{"exported with another one", `D=lease; export D=../other EXTRA; ` + search + `$D`, there},
		{"declared as a number", `declare -i D=../other; ` + search + `$D`, ""},
		{"declared without a value", `D=../other; typeset D; ` + search + `$D`, ""},
		{"from a script", `D=../other; . ./settings.sh; ` + search + `$D`, ""},
		{"changed", `D=../scripts; D=../other; ` + search + `$D`, there},
		{"instead of the environment", `WORK=..; ` + search + `$WORK/other`, there},
		{"unknown instead of the environment", `WORK=$(pwd); ` + search + `$WORK/other`, ""},
		{"extended", `D=../oth; D+=er; ` + search + `$D`, ""},
		{"with a list", `D=(../other lease); ` + search + `$D`, ""},
		{"only for a command", `D=../other true; ` + search + `$D`, ""},
		{"of a loop", `D=../other; for D in lease; do ` + search + `$D; done`, ""},
		{"from the input", `D=../other; read -r D; ` + search + `$D`, ""},
		{"removed", `D=../other; unset D; ` + search + `$D`, ""},
		{"of a subshell", `(D=../other); ` + search + `$D`, ""},
		{"in a subshell", `D=../other; (` + search + `$D)`, there},
		{"in a pipe", `true | D=../other; ` + search + `$D`, ""},
		{"with two words", search + `$TWO`, ""},
		{"with a modifier of zsh", search + `$WORK:h`, ""},
		{"with another expansion", search + `${WORK:-.}`, ""},
		{"in the pattern", `grep -rn "func $NAME(" .`, here},
		{"position", search + `$1`, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(run(c, c.TempDir(), "session", app, "Bash", toolInput{"command": test.command}, time.Now()), qt.Equals, test.want)
		})
	}
}

func TestSearchTool(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app := filepath.Join(project(c), "app")
	for _, test := range []struct {
		name  string
		input toolInput
		want  string
	}{
		{"declaration", toolInput{"pattern": `func \(l \*Lease\) Release`}, `go_query {"queries":[{"symbol":"Lease.Release"}]}`},
		{"uses", toolInput{"pattern": `NewLease\(`, "glob": "**/*.go"}, `go_query {"queries":[{"symbol":"NewLease","show":["references"]}]}`},
		{"uses by type", toolInput{"pattern": `NewLease`, "type": "go", "path": app}, `go_query {"queries":[{"symbol":"NewLease","show":["references"]}]}`},
		{"other files", toolInput{"pattern": `func NewLease`, "glob": "*.md"}, ""},
		{"text", toolInput{"pattern": `lease expired`, "type": "go"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			c.Assert(run(c, c.TempDir(), "session", app, "Grep", test.input, time.Now()), qt.Equals, test.want)
		})
	}
	c.Assert(run(c, c.TempDir(), "session", app, "Read", toolInput{"command": "grep -rn 'func NewLease' ."}, time.Now()), qt.Equals, "")
}

// The project loads while the agent still works with other tools.
func TestModulesToLoad(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := project(c)
	app, other := filepath.Join(dir, "app"), filepath.Join(dir, "other")
	third := filepath.Join(dir, "third")
	c.Assert(os.MkdirAll(third, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(third, "go.mod"), []byte("module example.com/third\n"), 0o600), qt.IsNil)
	for _, test := range []struct {
		name  string
		tool  string
		input toolInput
		want  []string
	}{
		{"look-up", "Bash", toolInput{"command": "grep -rn 'func NewLease' ."}, []string{app}},
		{"text in Go files", "Bash", toolInput{"command": "grep -rn --include=*.go 'lease expired' ."}, []string{app}},
		{"text in Go files elsewhere", "Bash", toolInput{"command": "grep -rn --include=*.go 'lease expired' ../other"}, []string{other}},
		{"text in files of a type", "Bash", toolInput{"command": "rg -t go 'lease expired' ../other ../third"}, []string{other, third}},
		{"files of a type", "Bash", toolInput{"command": "rg --files -g '*.go' ../other"}, []string{other}},
		{"text in one Go file", "Bash", toolInput{"command": "grep -n 'lease expired' ../other/a.go"}, []string{other}},
		{"text in the directory of git", "Bash", toolInput{"command": "git -C ../other grep -n 'lease expired' -- a.go"}, []string{other}},
		{"file in the directory of git", "Bash", toolInput{"command": "git -C ../other log -3 -- a.go"}, []string{other}},
		{"text in all files", "Bash", toolInput{"command": "grep -rn 'lease expired' ../other"}, nil},
		{"no Go files", "Bash", toolInput{"command": "rg -g '!*.go' 'lease expired' ../other"}, nil},
		{"filter of an output", "Bash", toolInput{"command": "ls | grep --include=*.go lease"}, nil},
		{"whole file", "Bash", toolInput{"command": "cat lease/lease.go | head -400"}, []string{app}},
		{"pattern", "Bash", toolInput{"command": "wc -l lease/*.go"}, []string{app}},
		{"absolute pattern", "Bash", toolInput{"command": "wc -l '" + filepath.ToSlash(other) + "/*.go'"}, []string{other}},
		{"another directory", "Bash", toolInput{"command": "cd ../other && cat a.go"}, []string{other}},
		{"two of three modules", "Bash", toolInput{"command": "cat a.go ../other/a.go ../third/a.go"}, []string{app, other}},
		{"other files", "Bash", toolInput{"command": "cat README.md; ls; git status"}, nil},
		{"unknown directory", "Bash", toolInput{"command": "cat $UNKNOWN/a.go"}, nil},
		{"no module", "Bash", toolInput{"command": "cat ../a.go"}, nil},
		{"search tool", "Grep", toolInput{"pattern": `func NewLease`, "path": other, "type": "go"}, []string{other}},
		{"text with the search tool", "Grep", toolInput{"pattern": "lease expired", "path": other, "glob": "*.go"}, []string{other}},
		{"text in all files with the search tool", "Grep", toolInput{"pattern": "lease expired", "path": other}, nil},
		{"no search", "Read", toolInput{"command": "cat a.go"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			data, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "session_id": "one", "cwd": app, "tool_name": test.tool, "tool_input": test.input})
			c.Assert(err, qt.IsNil)
			marks := c.TempDir()
			for range 2 { // The pause between two reminders does not matter.
				var loaded []string
				c.Assert(reminder.Run(c.Context(), strings.NewReader(string(data)), io.Discard, reminder.Session{Project: app, Marks: marks, Now: time.Now(),
					Load: func(_ context.Context, module string) bool { loaded = append(loaded, module); return true }}), qt.IsNil)
				c.Assert(loaded, qt.DeepEquals, test.want)
			}
		})
	}
}

// A subagent does not get the instructions of the agent that started it, and
// an agent loses them with a compaction.
func TestStartOfAnAgent(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir, err := filepath.EvalSymlinks(c.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	for _, name := range []string{
		"app/.git/HEAD", "app/go.mod", "app/lease/lease.go",
		"below/.git/HEAD", "below/go/go.mod", "below/web/index.ts",
		"several/.git/HEAD", "several/a/go.mod", "several/b/go.mod",
		"scripts/.git/HEAD", "scripts/run.py",
		"plain/other/go.mod",
	} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), nil, 0o600), qt.IsNil)
	}
	const shell, tool = "goplsd query --refs Lease.Release", `{"queries":[{"symbol":"Lease.Release"}`
	for _, test := range []struct {
		name, event, shell string
		codex, stopped     bool
		asked, want        string
	}{
		{name: "session", event: "SessionStart", shell: "app", asked: "app", want: shell},
		{name: "subagent", event: "SubagentStart", shell: "app", asked: "app", want: shell},
		{name: "below the module", event: "SessionStart", shell: "app/lease", asked: "app", want: shell},
		{name: "through a link", event: "SessionStart", shell: "link", asked: "app", want: shell},
		{name: "above the only module", event: "SessionStart", shell: "below", asked: "below/go", want: shell},
		{name: "beside the only module", event: "SubagentStart", shell: "below/web", asked: "below/go", want: shell},
		{name: "above two modules", event: "SessionStart", shell: "several", asked: "several", want: shell},
		{name: "session of Codex", event: "SessionStart", shell: "app", codex: true, asked: "app", want: tool},
		{name: "subagent of Codex", event: "SubagentStart", shell: "app", codex: true, asked: "app", want: tool},
		{name: "without a service", event: "SessionStart", shell: "app", stopped: true, asked: "app"},
		{name: "without Go code", event: "SessionStart", shell: "scripts"},
		{name: "without a checkout", event: "SessionStart", shell: "plain"},
		{name: "in a missing directory", event: "SessionStart", shell: "missing"},
		{name: "end of a session", event: "SessionEnd", shell: "app"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			if test.shell == "link" {
				err := os.Symlink(in("app"), in("link"))
				if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
					t.Skip("Windows symlink privilege is unavailable")
				}
				c.Assert(err, qt.IsNil)
			}
			start := map[string]any{"hook_event_name": test.event, "session_id": "one", "cwd": in(test.shell), "source": "startup"}
			session := reminder.Session{Project: in("app"), Marks: c.TempDir(), Now: time.Now()}
			switch {
			case test.codex && test.event == "SubagentStart":
				start["turn_id"] = "one" // Claude Code can have started Codex.
			case test.codex:
				session.Project = "" // Codex does not set the variable of Claude Code.
			}
			data, err := json.Marshal(start)
			c.Assert(err, qt.IsNil)
			for range 2 { // The text does not count as a reminder about a search.
				var asked string
				session.Load = func(_ context.Context, module string) bool { asked = module; return !test.stopped }
				var out strings.Builder
				c.Assert(reminder.Run(c.Context(), strings.NewReader(string(data)), &out, session), qt.IsNil)
				var place string
				if test.asked != "" {
					place = in(test.asked)
				}
				c.Assert(asked, qt.Equals, place)
				if test.want == "" {
					c.Assert(out.String(), qt.Equals, "")
					continue
				}
				var answer struct {
					Output map[string]string `json:"hookSpecificOutput"`
				}
				c.Assert(json.Unmarshal([]byte(out.String()), &answer), qt.IsNil)
				c.Assert(answer.Output["hookEventName"], qt.Equals, test.event)
				c.Assert(answer.Output["additionalContext"], qt.Contains, test.want)
			}
		})
	}
}

// The shell of an agent is often in a worktree, and goplsd answers about the
// directory of the session if the call does not name another one.
func TestDirectoryOfTheSession(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := project(c)
	app, other := filepath.Join(dir, "app"), filepath.Join(dir, "other")
	encoded, err := json.Marshal(app)
	c.Assert(err, qt.IsNil)
	hint := func(project, cwd string) string {
		return runFrom(c, project, c.TempDir(), "session", cwd, codex, toolInput{"command": "grep -rn 'func NewLease' ."}, time.Now())
	}
	const name = `go_query {"queries":[{"symbol":"NewLease"}]`
	elsewhere := name + `,"dir":` + string(encoded) + `}`
	c.Assert(hint(app, filepath.Join(app, "lease")), qt.Equals, name+"}")
	c.Assert(hint(filepath.Join(app, "lease"), app), qt.Equals, name+"}")
	c.Assert(hint(other, app), qt.Equals, elsewhere)
	c.Assert(hint(dir, app), qt.Equals, elsewhere) // The module is below.
	c.Assert(hint("", app), qt.Equals, elsewhere)

	file, err := json.Marshal(filepath.Join(app, "lease", "lease.go:10-13"))
	c.Assert(err, qt.IsNil)
	lines := toolInput{"command": "sed -n 10,13p lease/lease.go"}
	c.Assert(runFrom(c, other, c.TempDir(), "session", app, codex, lines, time.Now()), qt.Equals, `go_query {"queries":[{"symbol":`+string(file)+`}]}`)

	// A line with all kinds of questions.
	whole, err := json.Marshal(filepath.Join(app, "lease", "lease.go"))
	c.Assert(err, qt.IsNil)
	all := toolInput{"command": `grep -n '^func (l \*Lease) Release(' lease/lease.go; grep -n '^func ' lease/lease.go; rg -t go newPool lease; rg 'func .*Lease'`}
	c.Assert(runFrom(c, app, c.TempDir(), "session", app, codex, all, time.Now()), qt.Equals,
		`go_query {"queries":[{"symbol":"Lease.Release","file":`+string(whole)+`},{"file":`+string(whole)+`},{"symbol":"newPool","show":["references"]},{"search":"Lease"}]}`)
}

// The shell of the agent can be below its module, and a path can have a space.
func TestPathsInACommand(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app := filepath.Join(project(c), "app")
	spaced := filepath.Join(app, "it's here")
	c.Assert(os.Mkdir(spaced, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(spaced, "go.mod"), []byte("module example.com/spaced\n"), 0o600), qt.IsNil)
	hint := func(cwd, command string) string {
		return run(c, c.TempDir(), "session", cwd, "Bash", toolInput{"command": command}, time.Now())
	}
	c.Assert(hint(filepath.Join(app, "lease"), `grep -n '^func ' lease.go`), qt.Equals, "goplsd query lease.go")
	c.Assert(hint(filepath.Join(app, "docs"), `grep -n 'func NewLease' ../lease/lease.go; sed -n 10,13p ../lease/lease.go`), qt.Equals, "goplsd query ../lease/lease.go:NewLease ../lease/lease.go:10-13")
	quoted := "'" + strings.ReplaceAll(filepath.ToSlash(spaced), "'", `'\''`) + "'"
	c.Assert(hint(app, `grep -rn 'func NewLease' "it's here"; grep -n '^func ' lease/lease.go`), qt.Equals,
		"goplsd query -C "+quoted+" NewLease "+filepath.ToSlash(app)+"/lease/lease.go")
	c.Assert(hint(app, `grep -n '^func ' "it's here/a.go"`), qt.Equals, "goplsd query -C "+quoted+" a.go")
	c.Assert(hint(app, `grep -n '^func ' 'lease/a b.go'`), qt.Equals, "goplsd query 'lease/a b.go'")
}

func TestCallAboutAnotherWorktree(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir, err := filepath.EvalSymlinks(c.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	for _, name := range []string{
		"app/.git/HEAD", "app/go.mod", "app/lease/lease.go", "app/tools/go.mod",
		"app/worktrees/fix/.git", "app/worktrees/fix/go.mod", "app/worktrees/fix/lease/lease.go",
		"below/.git/HEAD", "below/go/go.mod", "below/web/index.ts",
		"below/worktrees/fix/.git", "below/worktrees/fix/go/go.mod",
		"work/.git/HEAD", "work/go.work", "work/a/go.mod", "work/b/go.mod", "work/alone/go.mod",
		"work/worktrees/fix/.git", "work/worktrees/fix/go.work", "work/worktrees/fix/a/go.mod",
		"broken/.git/HEAD", "broken/go.work", "broken/a/go.mod", "broken/b/go.mod",
		"plain/start/README.md", "plain/other/go.mod",
	} {
		var text string
		if filepath.Base(name) == "go.work" {
			text = "go 1.26.11\n\nuse (\n\t./a\n\t./b\n)\n"
		}
		if name == "broken/go.work" {
			text = "use (\n"
		}
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), []byte(text), 0o600), qt.IsNil)
	}
	const search = "mcp__goplsd__go_search"
	quoted, err := json.Marshal(in("somewhere")) // Windows needs a drive in an absolute path.
	c.Assert(err, qt.IsNil)
	elsewhere := strings.Trim(string(quoted), `"`) + "/"
	absolute := strings.NewReplacer(`"/somewhere/`, `"`+elsewhere, `|/somewhere/`, `|`+elsewhere)
	for _, test := range []struct{ name, started, shell, tool, arguments, want string }{
		{"same directory", "app", "app", search, `{}`, ""},
		{"same module", "app", "app/lease", search, `{}`, ""},
		{"worktree", "app", "app/worktrees/fix/lease", search, `{"query":"Lease"}`, "app/worktrees/fix"},
		{"main checkout from a worktree", "app/worktrees/fix", "app", search, `{}`, "app"},
		{"other server name", "app", "app/worktrees/fix", "mcp__my__go__go_symbol_references", `{"symbol":"Lease"}`, "app/worktrees/fix"},
		{"other module", "app", "app/tools", search, `{}`, "app/tools"},
		{"with a directory", "app", "app/worktrees/fix", search, `{"dir":"/somewhere"}`, ""},
		{"with a file", "app", "app/worktrees/fix", "mcp__goplsd__go_symbol_source", `{"file":"/somewhere/a.go"}`, ""},
		{"with the file of a caller", "app", "app/worktrees/fix", "mcp__goplsd__go_call_hierarchy", `{"from_file":"/somewhere/a.go"}`, ""},
		{"with files", "app", "app/worktrees/fix", "mcp__goplsd__go_diagnostics", `{"files":["/somewhere/a.go"]}`, ""},
		{"with a file URI", "app", "app/worktrees/fix", "mcp__goplsd__go_symbol_source", `{"file":"file:///somewhere/a.go"}`, ""},
		{"with a relative file", "app", "app/worktrees/fix", "mcp__goplsd__go_symbol_source", `{"file":"lease/lease.go"}`, "app/worktrees/fix"},
		{"with relative files", "app", "app/worktrees/fix", "mcp__goplsd__go_diagnostics", `{"files":["lease/lease.go"]}`, "app/worktrees/fix"},
		{"with a query", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"queries":[{"symbol":"Lease"},{"file":"/somewhere/a.go"}]}`, "app/worktrees/fix"},
		{"with a name beside a place", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"queries":[{"symbol":"/somewhere/a.go:12|Lease"}]}`, "app/worktrees/fix"},
		{"with two places", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"queries":[{"symbol":"/somewhere/a.go:12|/somewhere/b.go:3"}]}`, ""},
		{"with a query and a directory", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"queries":[{"symbol":"Lease"}],"dir":"/somewhere"}`, ""},
		{"with a query of other files", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"queries":[{"symbol":"Lease","file":"/somewhere/a.go"},{"file":"/somewhere/a.go"}]}`, ""},
		{"with a query without a list", "app", "app/worktrees/fix", "mcp__goplsd__go_query", `{"file":"/somewhere/a.go"}`, ""},
		{"tool without a directory", "app", "app/worktrees/fix", "mcp__goplsd__goplsd_contexts", `{}`, ""},
		{"tool of Claude Code", "app", "app/worktrees/fix", "go_search", `{}`, ""},
		{"no tool", "app", "app/worktrees/fix", "", `{}`, ""},
		{"outside a module", "app", "below/web", search, `{}`, ""},
		{"module below the start", "below", "below/go", search, `{}`, ""},
		{"module below another checkout", "below", "below/worktrees/fix/go", search, `{}`, "below/worktrees/fix/go"},
		{"module of the workspace", "work/a", "work/b", search, `{}`, ""},
		{"module of the workspace from above", "work", "work/b", search, `{}`, ""},
		{"module outside the workspace", "work/a", "work/alone", search, `{}`, "work/alone"},
		{"unreadable workspace", "broken/a", "broken/b", search, `{}`, ""},
		{"without checkouts", "plain/start", "plain/other", search, `{}`, "plain/other"},
		{"worktree of the workspace", "work", "work/worktrees/fix/a", search, `{}`, "work/worktrees/fix/a"},
		{"unknown start", "", "app", search, `{}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			shell, err := json.Marshal(in(test.shell))
			c.Assert(err, qt.IsNil)
			started := test.started
			if started != "" {
				started = in(started)
			}
			arguments := absolute.Replace(test.arguments)
			marks := c.TempDir()
			for range 2 { // There is no pause.
				var out strings.Builder
				err := reminder.Run(c.Context(), strings.NewReader(`{"hook_event_name":"PreToolUse","session_id":"one","cwd":`+string(shell)+`,"tool_name":"`+test.tool+`","tool_input":`+arguments+`}`), &out, reminder.Session{Project: started, Marks: marks, Now: time.Now()})
				c.Assert(err, qt.IsNil)
				if test.want == "" {
					c.Assert(out.String(), qt.Equals, "")
					continue
				}
				var answer struct {
					Output map[string]string `json:"hookSpecificOutput"`
				}
				c.Assert(json.Unmarshal([]byte(out.String()), &answer), qt.IsNil)
				place, err := json.Marshal(in(test.want))
				c.Assert(err, qt.IsNil)
				c.Assert(answer.Output, qt.DeepEquals, map[string]string{
					"hookEventName":     "PreToolUse",
					"additionalContext": "goplsd answers about " + started + " here, but the shell is in " + in(test.want) + `. For the code there, repeat the call with "dir": ` + string(place) + ".",
				})
			}
		})
	}
}

// The agent needs the directory also if the time of its call cannot be noted.
func TestCallAboutAnotherWorktreeWithoutACache(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app := filepath.Join(project(c), "app")
	fix := filepath.Join(c.TempDir(), "fix")
	c.Assert(os.Mkdir(fix, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(fix, "go.mod"), nil, 0o600), qt.IsNil)
	marks := filepath.Join(c.TempDir(), "file")
	c.Assert(os.WriteFile(marks, nil, 0o600), qt.IsNil)
	call, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "session_id": "one", "cwd": fix,
		"tool_name": "mcp__goplsd__go_search", "tool_input": map[string]any{"query": "Lease"}})
	c.Assert(err, qt.IsNil)
	var out strings.Builder
	err = reminder.Run(c.Context(), strings.NewReader(string(call)), &out, reminder.Session{Project: app, Marks: marks, Now: time.Now()})
	c.Assert(err, qt.IsNotNil)
	c.Assert(out.String(), qt.Contains, "additionalContext")
}

func TestOneReminderForCallsAtTheSameTime(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app := filepath.Join(project(c), "app")
	marks := c.TempDir()
	now := time.Now()
	for _, after := range []time.Duration{0, 15 * time.Minute} { // The second one follows an old reminder.
		var shown atomic.Int32
		var group sync.WaitGroup
		for range 20 {
			group.Go(func() {
				if run(c, marks, "session", app, "Bash", toolInput{"command": "grep -rn 'func NewLease' ."}, now.Add(after)) != "" {
					shown.Add(1)
				}
			})
		}
		group.Wait()
		c.Assert(shown.Load(), qt.Equals, int32(1))
	}
}

// An agent that uses goplsd gets the next reminder sooner.
func TestShorterPauseForAUserOfGoplsd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tool string
		input      toolInput
		uses       bool
	}{
		{"shell command", "Bash", toolInput{"command": "cd app && goplsd query NewLease | head -50"}, true},
		{"tool", "mcp__plugin_goplsd_goplsd__go_search", toolInput{"query": "NewLease"}, true},
		{"shell command on Windows", "Bash", toolInput{"command": "goplsd.exe query NewLease"}, true},
		{"upper case on Windows", "Bash", toolInput{"command": "GOPLSD.EXE query NewLease"}, true},
		{"other command of goplsd", "Bash", toolInput{"command": "goplsd status"}, false},
		{"its name in a text", "Bash", toolInput{"command": "echo goplsd query NewLease"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			app := filepath.Join(project(c), "app")
			marks := filepath.Join(c.TempDir(), "reminders")
			now := time.Now()
			search := func(session string, after time.Duration) bool {
				return run(c, marks, session, app, "Bash", toolInput{"command": "grep -rn 'func NewLease' ."}, now.Add(after)) != ""
			}
			c.Assert(search("one", 0), qt.IsTrue)
			c.Assert(run(c, marks, "one", app, tc.tool, tc.input, now.Add(30*time.Second)), qt.Equals, "")
			c.Assert(search("one", time.Minute), qt.IsFalse)
			c.Assert(search("one", 3*time.Minute), qt.Equals, tc.uses)
			c.Assert(search("one", 4*time.Minute), qt.IsFalse)
			c.Assert(search("one", 6*time.Minute), qt.Equals, tc.uses)
			// The use says nothing about another agent.
			c.Assert(search("two", 6*time.Minute), qt.IsTrue)
			c.Assert(search("two", 9*time.Minute), qt.IsFalse)
			// After half an hour without another question, the pause is the longer one.
			c.Assert(search("one", 32*time.Minute), qt.IsTrue)
			c.Assert(search("one", 35*time.Minute), qt.IsFalse)
			c.Assert(search("one", 43*time.Minute), qt.IsTrue)
		})
	}
}

func TestPauseBetweenReminders(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app := filepath.Join(project(c), "app")
	marks := filepath.Join(c.TempDir(), "cache", "reminders")
	now := time.Now()
	search := func(session, command string, after time.Duration) bool {
		return run(c, marks, session, app, "Bash", toolInput{"command": command}, now.Add(after)) != ""
	}
	const lookup = "grep -rn 'func NewLease' ."
	c.Assert(search("one", "go build ./...", 0), qt.IsFalse)
	c.Assert(search("one", lookup, 0), qt.IsTrue) // The command before does not count.
	c.Assert(search("one", lookup, 9*time.Minute), qt.IsFalse)
	c.Assert(search("two", lookup, 9*time.Minute), qt.IsTrue)
	c.Assert(search("one", lookup, 11*time.Minute), qt.IsTrue)
	c.Assert(search("one", lookup, 20*time.Minute), qt.IsFalse)

	entries, err := os.ReadDir(marks)
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 3) // Each reminder has a file of its own.
	for _, entry := range entries {
		info, err := entry.Info()
		c.Assert(err, qt.IsNil)
		c.Assert(info.Size(), qt.Equals, int64(0))
	}
	// Other sessions of the last day stay.
	c.Assert(search("three", lookup, 24*time.Hour+10*time.Minute), qt.IsTrue)
	entries, err = os.ReadDir(marks)
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 2)
}

func TestInput(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	app, err := json.Marshal(filepath.Join(project(c), "app"))
	c.Assert(err, qt.IsNil)
	call := func(event, agent string) string {
		return `{"hook_event_name":"` + event + `","agent_id":"` + agent + `","cwd":` + string(app) + `,"tool_name":"Bash","tool_input":{"command":"grep -rn 'func NewLease' ."}}`
	}
	marks := c.TempDir()
	for _, test := range []struct {
		name, input, fails string
		answers            bool
	}{
		{name: "call", input: call("PreToolUse", ""), answers: true},
		{name: "same agent", input: call("PreToolUse", "")},
		{name: "subagent", input: call("PreToolUse", "a1"), answers: true},
		{name: "other event", input: call("PostToolUse", "a2")},
		{name: "no directory", input: `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"grep -rn 'func NewLease' ."}}`},
		{name: "empty", input: "", fails: "the input is not a tool call: .*"},
		{name: "too long", input: strings.Repeat(" ", 1<<20) + call("PreToolUse", "a3")},
	} {
		var out strings.Builder
		err := reminder.Run(c.Context(), strings.NewReader(test.input), &out, reminder.Session{Marks: marks, Now: time.Now()})
		if test.fails != "" {
			c.Assert(err, qt.ErrorMatches, test.fails, qt.Commentf(test.name))
		} else {
			c.Assert(err, qt.IsNil, qt.Commentf(test.name))
		}
		c.Assert(out.Len() != 0, qt.Equals, test.answers, qt.Commentf(test.name))
	}
}
