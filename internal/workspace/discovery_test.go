package workspace

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func testResolver(t testing.TB) *Resolver {
	t.Helper()
	c := qt.New(t)
	goName := os.Getenv("GO")
	if goName == "" {
		goName = "go"
	}
	sdk, err := exec.LookPath(goName)
	c.Assert(err, qt.IsNil)
	environment := environmentMap(os.Environ())
	for key := range environment {
		if project.GoEnvironmentKey(key) {
			delete(environment, key)
		}
	}
	environment["PATH"] = filepath.Dir(sdk) + string(filepath.ListSeparator) + environment["PATH"]
	environment["GOPATH"], environment["GOCACHE"], environment["CGO_ENABLED"] = t.TempDir(), t.TempDir(), "0"
	return NewResolver(sdk, environmentList(environment))
}

func canonical(t testing.TB, path string) string {
	t.Helper()
	c := qt.New(t)
	resolved, err := project.CanonicalPath(path)
	c.Assert(err, qt.IsNil)
	return resolved
}

func registration(t testing.TB, root string) project.Project {
	t.Helper()
	c := qt.New(t)
	config, err := project.Validate(project.Config{Root: root})
	c.Assert(err, qt.IsNil)
	return project.Project{Config: config, ID: "p-fixture", ResolvedRoot: canonical(t, root), Revision: 1, Available: true}
}

func gitCommand(t testing.TB, directory string, arguments ...string) string {
	t.Helper()
	c := qt.New(t)
	git, err := exec.LookPath("git")
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// #nosec G204 -- Git argv is constructed solely from owned test fixture paths; it is never interpreted by a shell.
	command := exec.CommandContext(ctx, git, arguments...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
	data, err := command.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("git %q: %s", arguments, data))
	return string(data)
}

func writeFixture(t testing.TB, path, content string) {
	t.Helper()
	c := qt.New(t)
	c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
	// #nosec G703 -- This helper writes only caller-owned temporary repository/module fixtures.
	c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
}

func repository(t testing.TB) string {
	t.Helper()
	root := canonical(t, t.TempDir())
	gitCommand(t, root, "init", "-b", "main")
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/shared\n\ngo 1.26.0\n")
	writeFixture(t, filepath.Join(root, "main.go"), "package shared\nfunc Parent() {}\n")
	gitCommand(t, root, "add", ".")
	// Callers add worktrees immediately. Background maintenance can prune
	// a new worktree directory before Git writes its initialization lock.
	gitCommand(t, root, "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false", "commit", "-m", "fixture")
	return root
}

func BenchmarkResolveWithSiblingWorktrees(b *testing.B) {
	for _, count := range []int{1, 5, 10} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			root := repository(b)
			siblings := canonical(b, b.TempDir())
			for i := 1; i < count; i++ {
				gitCommand(b, root, "worktree", "add", "--detach", filepath.Join(siblings, strconv.Itoa(i)), "HEAD")
			}
			p, r := registration(b, root), testResolver(b)
			run := r.Run
			var gitCalls int
			r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
				if arguments[0] == "rev-parse" || arguments[0] == "worktree" {
					gitCalls++
				}
				return run(ctx, executable, directory, environment, arguments)
			}
			for b.Loop() {
				if _, err := r.Resolve(b.Context(), p, root, "", "backend"); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(gitCalls)/float64(b.N), "git-cmds/op")
		})
	}
}

func code(t *testing.T, err error) contract.Code {
	t.Helper()
	c := qt.New(t)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	return failure.Data().Code
}

func checkoutAt(t *testing.T, checkouts []Checkout, path string) Checkout {
	t.Helper()
	c := qt.New(t)
	canonicalPath := canonical(t, path)
	index := slices.IndexFunc(checkouts, func(checkout Checkout) bool { return checkout.Root == canonicalPath })
	c.Assert(index >= 0, qt.IsTrue, qt.Commentf("missing checkout at %q", path))
	return checkouts[index]
}

func TestWorktreeParserPreservesMachinePathBytesAndMetadata(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	unusualName := "space unicode-ветка\tline\ncarriage\r"
	root := filepath.Join(t.TempDir(), unusualName)
	bare := filepath.Join(t.TempDir(), "bare")
	data := []byte("worktree " + root + "\x00HEAD deadbeef\x00detached\x00locked why\tline\n\x00prunable absent metadata\x00future attribute\x00\x00worktree " + bare + "\x00bare\x00\x00")
	checkouts, err := ParseWorktrees(data)
	c.Assert(err, qt.IsNil)
	c.Assert(checkouts, qt.HasLen, 2)
	c.Assert(checkouts[0].Root, qt.Equals, root)
	c.Assert(checkouts[0].Detached && checkouts[0].Locked && checkouts[0].Prunable, qt.IsTrue)
	c.Assert(checkouts[0].LockReason, qt.Equals, "why\tline\n")
	c.Assert(checkouts[1].Bare, qt.IsTrue)
	invalid := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "truncated", data: "worktree " + root},
		{name: "truncated final empty field", data: "worktree " + root + "\x00"},
		{name: "relative", data: "worktree relative\x00\x00"},
		{name: "missing record", data: "HEAD deadbeef\x00\x00"},
		{name: "missing boundary", data: "worktree " + root + "\x00worktree " + bare + "\x00\x00"},
	}
	for _, test := range invalid {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			_, err := ParseWorktrees([]byte(test.data))
			c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
		})
	}
}

func TestRealWorktreeDiscoveryMoveRecreationAndLock(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	sibling := filepath.Join(t.TempDir(), "branch space unicode-ветка")
	if runtime.GOOS != "windows" {
		sibling += "\tline\ncarriage\r"
	}
	gitCommand(t, root, "worktree", "add", "--detach", sibling, "HEAD")
	gitCommand(t, root, "worktree", "lock", "--reason", "fixture lock reason", sibling)
	r := testResolver(t)
	p := registration(t, root)
	checkouts, err := r.Discover(t.Context(), p)
	c.Assert(err, qt.IsNil)
	c.Assert(checkouts, qt.HasLen, 2)
	main, child := checkoutAt(t, checkouts, root), checkoutAt(t, checkouts, sibling)
	c.Assert(main.Available && child.Available && child.Detached && child.Locked, qt.IsTrue)
	c.Assert(child.LockReason, qt.Equals, "fixture lock reason")
	c.Assert(main.RepositoryID, qt.Equals, child.RepositoryID)
	c.Assert(main.ID, qt.Not(qt.Equals), child.ID)
	c.Assert(child.GitDirectory, qt.Not(qt.Equals), main.GitDirectory)
	gitCommand(t, root, "worktree", "unlock", sibling)
	moved := filepath.Join(t.TempDir(), "moved")
	gitCommand(t, root, "worktree", "move", sibling, moved)
	checkouts, err = r.Discover(t.Context(), p)
	c.Assert(err, qt.IsNil)
	movedCheckout := checkoutAt(t, checkouts, moved)
	c.Assert(movedCheckout.ID, qt.Equals, child.ID)
	c.Assert(movedCheckout.Generation, qt.Not(qt.Equals), child.Generation)
	c.Assert(slices.ContainsFunc(checkouts, func(checkout Checkout) bool { return checkout.Root == sibling }), qt.IsFalse)
	gitCommand(t, root, "worktree", "remove", moved)
	gitCommand(t, root, "worktree", "add", "--detach", moved, "HEAD")
	// A fresh resolver simulates a daemon restart with no identity cache.
	checkouts, err = testResolver(t).Discover(t.Context(), p)
	c.Assert(err, qt.IsNil)
	recreated := checkoutAt(t, checkouts, moved)
	c.Assert(recreated.ID == child.ID || recreated.Generation == movedCheckout.Generation, qt.IsFalse)
	c.Assert(os.RemoveAll(moved), qt.IsNil)
	checkouts, err = r.Discover(t.Context(), p)
	c.Assert(err, qt.IsNil)
	prunable := checkoutAt(t, checkouts, moved)
	c.Assert(prunable.Available, qt.IsFalse)
	c.Assert(prunable.Prunable, qt.IsTrue)
	c.Assert(prunable.PruneReason, qt.Not(qt.Equals), "")
}

func TestBareRepositoryAndGitlessMissingRoot(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	gitCommand(t, root, "clone", "--bare", root, bare)
	worktree := filepath.Join(t.TempDir(), "worktree")
	gitCommand(t, bare, "worktree", "add", "--detach", worktree, "HEAD")
	r := testResolver(t)
	checkouts, err := r.Discover(t.Context(), registration(t, bare))
	c.Assert(err, qt.IsNil)
	c.Assert(checkouts, qt.HasLen, 2)
	c.Assert(checkoutAt(t, checkouts, bare).Bare, qt.IsTrue)
	c.Assert(checkoutAt(t, checkouts, bare).Available, qt.IsFalse)
	c.Assert(checkoutAt(t, checkouts, worktree).Available, qt.IsTrue)
	gitless := registration(t, t.TempDir())
	checkouts, err = r.Discover(t.Context(), gitless)
	c.Assert(err, qt.IsNil)
	c.Assert(checkouts, qt.HasLen, 1)
	c.Assert(checkouts[0].GitDirectory, qt.Equals, "")
	c.Assert(checkouts[0].Available, qt.IsTrue)
	c.Assert(os.Remove(gitless.Root), qt.IsNil)
	checkouts, err = r.Discover(t.Context(), gitless)
	c.Assert(err, qt.IsNil)
	c.Assert(checkouts[0].Available, qt.IsFalse)
}

func TestStaleWorktreeRecordNeverAdmitsAnUnrelatedDirectory(t *testing.T) {
	t.Parallel()
	for _, foreignRepository := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary module", true: "different repository"}[foreignRepository], func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := repository(t)
			child := filepath.Join(root, ".worktrees", "stale")
			gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
			c.Assert(os.RemoveAll(child), qt.IsNil)
			singleModule(t, child, "example.com/unrelated")
			if foreignRepository {
				gitCommand(t, child, "init", "-b", "main")
			}
			r := testResolver(t)
			p := registration(t, root)
			checkouts, err := r.Discover(t.Context(), p)
			c.Assert(err, qt.IsNil)
			stale := checkoutAt(t, checkouts, child)
			c.Assert(stale.Available, qt.IsFalse)
			c.Assert(stale.UnavailableReason, qt.Equals, "git_membership_unverified")
			_, err = r.Resolve(t.Context(), p, child, "", "backend")
			c.Assert(code(t, err), qt.Equals, contract.CodeUnavailableRoot)
		})
	}
}

func TestDiscoveryFailureIsTypedAndDoesNotDiscardRegistration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	p := registration(t, root)
	r := testResolver(t)
	r.Run = func(context.Context, string, string, []string, []string) ([]byte, error) {
		return nil, context.DeadlineExceeded
	}
	_, err := r.Discover(t.Context(), p)
	c.Assert(code(t, err), qt.Equals, contract.CodeTimeout)
	r.Run = func(_ context.Context, _ string, _ string, _ []string, arguments []string) ([]byte, error) {
		if arguments[0] == "rev-parse" {
			return []byte(filepath.Join(root, ".git") + "\n"), nil
		}
		return []byte("malformed\x00"), nil
	}
	_, err = r.Discover(t.Context(), p)
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(p.ID, qt.Equals, "p-fixture")
	c.Assert(p.ResolvedRoot, qt.Equals, root)
}

func TestProfileInspectionDoesNotExposeEnvironmentOrSettings(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	profile := ResolvedProfile{Environment: []string{"GOFLAGS=private-input"}, LaunchEnvironment: []string{"PATH=private-input"}, BuildFlags: []string{"private-input"}, Settings: map[string]json.RawMessage{"analysis": json.RawMessage(`"private-input"`)}, Configured: map[string]string{"goos": "linux"}}
	inspection := (Context{Profile: profile}).Inspection()
	data, err := json.Marshal(inspection)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "private-input")
	c.Assert(profile.BuildFlags[0], qt.Equals, "private-input")
	c.Assert(inspection.Profile.Environment, qt.IsNil)
}

func TestCheckoutMembershipPreservesNewlinePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows disallows newlines in filenames")
	}
	root := repository(t)
	childName := "linked\ncheckout"
	child := filepath.Join(canonical(t, t.TempDir()), childName)
	gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
	r := testResolver(t)
	environment := r.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(root, ".git")
	want := strings.TrimSuffix(gitCommand(t, child, "rev-parse", "--absolute-git-dir"), "\n")
	observed, err := r.checkoutMembership(t.Context(), git, child, common, environmentList(environment))
	if err != nil || observed != want {
		t.Fatalf("checkout membership = %q, %v, want %q", observed, err, want)
	}
}
