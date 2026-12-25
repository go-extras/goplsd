package cli_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/cli"
	"github.com/go-extras/goplsd/internal/version"
)

type gitFixture struct {
	t    *testing.T
	root string
}

func newGitFixture(t *testing.T) gitFixture {
	t.Helper()
	c := qt.New(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if value, ok := os.LookupEnv(name); ok {
			c.Setenv(name, value) // It comes back after the test.
			c.Assert(os.Unsetenv(name), qt.IsNil)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	fixture := gitFixture{t, root}
	fixture.git("init", "-q", "-b", "main")
	return fixture
}

func (f gitFixture) git(arguments ...string) string {
	f.t.Helper()
	// #nosec G204 -- The arguments are those of the tests.
	command := exec.CommandContext(f.t.Context(), "git", append([]string{"-C", f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.autocrlf=false", "-c", "commit.gpgsign=false"}, arguments...)...)
	output, err := command.CombinedOutput()
	qt.New(f.t).Assert(err, qt.IsNil, qt.Commentf("git %v: %s", arguments, output))
	return strings.TrimSpace(string(output))
}

func (f gitFixture) write(files map[string]string) {
	f.t.Helper()
	c := qt.New(f.t)
	for name, content := range files {
		path := filepath.Join(f.root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
}

func (f gitFixture) query(arguments ...string) (code int, stdout, stderr string) {
	var out, problems strings.Builder
	code = cli.Run(append([]string{"query", "--runtime-dir", filepath.Join(f.root, "absent"), "-C", f.root}, arguments...), &out, &problems, version.Info{})
	return code, out.String(), problems.String()
}

// changedBranch has a commit that is only on main, one on the branch, and
// changes that are not committed.
func changedBranch(t *testing.T) (fixture gitFixture, base string) {
	t.Helper()
	fixture = newGitFixture(t)
	fixture.write(map[string]string{
		"go.mod":              "module example.com/app\n",
		"store/store.go":      "package store\n\nfunc Open(name string) {}\n\nfunc Close() {}\n\nfunc Moved() {}\n",
		"store/gone.go":       "package store\n\nfunc Gone() {}\n",
		"store/store_test.go": "package store\n\nfunc TestOpen() {}\n",
		"main.go":             "package main\n\nfunc main() {}\n",
	})
	fixture.git("add", ".")
	fixture.git("commit", "-q", "-m", "one")
	base = fixture.git("rev-parse", "HEAD")
	fixture.git("checkout", "-q", "-b", "topic")
	fixture.write(map[string]string{"store/store.go": "package store\n\nfunc Open(name string, wait bool) {}\n\n// Close closes it.\nfunc Close() {}\n"})
	fixture.git("commit", "-q", "-a", "-m", "two")
	fixture.git("checkout", "-q", "main")
	fixture.write(map[string]string{"main.go": "package main\n\nfunc main() { onlyThere() }\n"})
	fixture.git("commit", "-q", "-a", "-m", "three")
	fixture.git("checkout", "-q", "topic")
	fixture.git("rm", "-q", "store/gone.go")
	fixture.write(map[string]string{
		"store/lease.go":        "package store\n\nconst (\n\tShort = 1\n\tLong  = 2\n)\n\ntype Lease struct{}\n\nfunc (l *Lease) Release() {\n\tClose()\n}\n\nfunc Moved() {}\n",
		"store/store_test.go":   "package store\n\nfunc TestOpen() { Open(\"\", true) }\n",
		"main.go":               "package main\n\nimport _ \"embed\"\n\nfunc main() {}\n",
		"testdata/a.go":         "package a\n\nfunc F() {}\n",
		"docs/a.md":             "text\n",
		".gitignore":            "ignored.go\n",
		"ignored.go":            "package main\n\nfunc ignored() {}\n",
		"with space/b\u00e9.go": "package b\n\nvar B int\n",
	})
	return fixture, base[:12]
}

func TestQueryChanged(t *testing.T) {
	c := qt.New(t)
	fixture, base := changedBranch(t)
	heading := func(since, where string) string {
		return "Go declarations that have changed since " + since + where + ", with the changes that are not committed\nPaths are relative to " + filepath.ToSlash(fixture.root) + "\n"
	}
	common := base + ", the last commit in common with main"
	inStore := `
store (package store)
	new lease.go:4-5 const Short, Long
	new lease.go:8 type Lease struct
	new lease.go:10-12 func (l *Lease) Release()
	changed store.go:3 func Open(name string, wait bool)
		before: func Open(name string)
	comments store.go:5-6 func Close()
	changed store_test.go:3 func TestOpen()
	removed gone.go func Gone()
`
	all := heading(common, "") + `
. (package main)
	imports, comments or moved declarations: main.go
` + inStore + `
with space (package b)
	new bé.go:3 var B int

Other files: .gitignore, docs/a.md, testdata/a.go
`
	for _, revision := range []string{"main", "main...", "main...HEAD", "main..HEAD", "main..", "main...topic"} {
		code, stdout, stderr := fixture.query("--changed", revision)
		c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
		c.Assert(stdout, qt.Equals, all)
		c.Assert(stderr, qt.Equals, "")
	}
	for _, limit := range []string{"store", "./store/", "./store/...", filepath.Join(fixture.root, "store")} {
		code, stdout, stderr := fixture.query("--changed", "main", limit)
		c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
		c.Assert(stdout, qt.Equals, heading(common, ", in "+limit)+inStore)
	}
	// Without a path, the answer is about the complete repository, whatever git
	// diff shows there.
	fixture.git("config", "diff.relative", "true")
	code, stdout, _ := fixture.query("-C", filepath.Join(fixture.root, "store"), "--changed", "main")
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Equals, all)
	code, stdout, _ = fixture.query("-C", filepath.Join(fixture.root, "store"), "--changed", "main", "...")
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Equals, heading(common, ", in ...")+inStore)

	code, stdout, _ = fixture.query("--changed", "HEAD", "store/store.go", "docs")
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Contains, "\nnone\n\nOther files: docs/a.md\n")
	code, stdout, _ = fixture.query("--changed", "HEAD", "go.mod")
	c.Assert(code, qt.Equals, 0)
	c.Assert(stdout, qt.Matches, `No file has changed since HEAD \([0-9a-f]{12}\), in go.mod\.\n`)

	// The end of a range need not be checked out.
	code, stdout, stderr := fixture.query("--changed", "topic..main", "--source")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(stdout, qt.Equals, "Go declarations that have changed since "+base+", the last commit in common with topic, up to main ("+fixture.git("rev-parse", "main")[:12]+")\nPaths are relative to "+filepath.ToSlash(fixture.root)+
		"\n\n. (package main)\n\tchanged main.go:3 func main()\n\nmain.go:3 changed\n```go\nfunc main() { onlyThere() }\n```\n")
	code, stdout, stderr = fixture.query("--changed", "topic..main", "--refs")
	c.Assert(code, qt.Equals, 1)
	c.Assert(stdout, qt.Equals, "")
	c.Assert(stderr, qt.Contains, "use the command in a worktree of it")

	code, stdout, stderr = fixture.query("--source", "store", "--changed", "main")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	source := strings.TrimPrefix(stdout, heading(common, ", in store")+inStore)
	c.Assert(strings.HasPrefix(source, "\nstore/lease.go:4 new\n```go\n\tShort = 1\n```\n"), qt.IsTrue, qt.Commentf(source))
	c.Assert(source, qt.Contains, "\nstore/lease.go:10-12 new\n```go\nfunc (l *Lease) Release() {\n\tClose()\n}\n```\n")
	c.Assert(strings.HasSuffix(source, "\nstore/store_test.go:3 changed\n```go\nfunc TestOpen() { Open(\"\", true) }\n```\n"), qt.IsTrue, qt.Commentf(source))
	c.Assert(source, qt.Not(qt.Contains), "Close closes it") // Only a comment.

	// Without the service, the list is still useful.
	code, stdout, stderr = fixture.query("--changed", "main", "--refs", "store")
	c.Assert(code, qt.Equals, 1)
	c.Assert(stdout, qt.Equals, heading(common, ", in store")+inStore)
	c.Assert(stderr, qt.Contains, "goplsd is not running")
}

func TestQueryChangedIsShort(t *testing.T) {
	c := qt.New(t)
	fixture := newGitFixture(t)
	fixture.git("commit", "-q", "--allow-empty", "-m", "one")
	files := make(map[string]string)
	for i := range 60 {
		var text strings.Builder
		fmt.Fprintf(&text, "package p%d\n", i)
		for j := range 40 {
			fmt.Fprintf(&text, "\n// F%d has some text.\nfunc F%d(name string) string { return name }\n", j, j)
		}
		files[fmt.Sprintf("p%d/p.go", i)] = text.String()
	}
	fixture.write(files)
	for _, flags := range [][]string{nil, {"--source"}} {
		code, stdout, stderr := fixture.query(append([]string{"--changed", "HEAD"}, flags...)...)
		c.Assert(code, qt.Equals, 0)
		c.Assert(len(stdout) < 30_000, qt.IsTrue, qt.Commentf("%d", len(stdout)))
		c.Assert(len(stdout) > 25_000, qt.IsTrue, qt.Commentf("%d", len(stdout)))
		c.Assert(stdout, qt.Matches, `(?s).*\t\.\.\. and \d+ new\n(\np\d+ \(package p\d+\): 40 new\n)+(\np.*)?`)
		c.Assert(stderr, qt.Contains, "Add a path to the command.")
	}
}

func TestQueryChangedFails(t *testing.T) {
	c := qt.New(t)
	fixture := newGitFixture(t)
	fixture.git("commit", "-q", "--allow-empty", "-m", "one")
	for _, test := range []struct{ dir, revision, want string }{
		{fixture.root, "absent", "git knows no revision \"absent\""},
		{fixture.root, "--all", "git knows no revision \"--all\""},
		{fixture.root, "main..absent", "git knows no revision \"absent\""},
		{filepath.Dir(fixture.root), "main", "git: fatal: not a git repository"},
	} {
		code, stdout, stderr := fixture.query("-C", test.dir, "--changed="+test.revision)
		c.Check(code, qt.Equals, 1)
		c.Check(stdout, qt.Equals, "")
		c.Check(stderr, qt.Contains, test.want)
	}
}

// A file that cannot be compared has not lost its declarations.
func TestQueryChangedSkipsLargeFiles(t *testing.T) {
	c := qt.New(t)
	fixture := newGitFixture(t)
	large := "package a\n\nfunc F() {}\n" + strings.Repeat("//"+strings.Repeat("x", 1021)+"\n", 16<<10)
	fixture.write(map[string]string{"a.go": "package a\n\nfunc F() {}\n", "b.go": large, "c.go": "package a\n"})
	fixture.git("add", ".")
	fixture.git("commit", "-q", "-m", "one")
	fixture.write(map[string]string{"a.go": large, "b.go": "package a\n\nfunc F() {}\n", "c.go": "package a\n\nfunc G() {}\n"})
	code, stdout, stderr := fixture.query("--changed", "HEAD")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	const want = "\n\n. (package a)\n\tnew c.go:3 func G()\n\nNot compared, because they are not regular files or larger than 16 MB: a.go, b.go\n"
	c.Assert(strings.HasSuffix(stdout, want), qt.IsTrue, qt.Commentf(stdout))
	fixture.git("commit", "-q", "-a", "-m", "two")
	fixture.git("checkout", "-q", "HEAD~1")
	code, stdout, stderr = fixture.query("--changed", "main~1..main")
	c.Assert(code, qt.Equals, 0, qt.Commentf(stderr))
	c.Assert(strings.HasSuffix(stdout, want), qt.IsTrue, qt.Commentf(stdout))
}
