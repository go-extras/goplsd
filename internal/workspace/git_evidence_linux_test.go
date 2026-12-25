package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
)

func TestGitEvidenceFollowsSystemGitSelectionAndWorktreeRegistry(t *testing.T) {
	testdir.UseHome(t, t.TempDir())
	root := repository(t)
	p := registration(t, root)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	r := NewResolver("", os.Environ())
	ctx := t.Context()
	expected, err := r.discover(ctx, p, checkoutScope{target: root, includeNested: true})
	if err != nil {
		t.Fatal(err)
	}
	evidence := r.captureGitEvidence(ctx, p, root, expected)
	if evidence == nil {
		t.Fatal("missing proof for primary checkout")
	}
	check := func(want bool) {
		t.Helper()
		got, ok := r.cachedGitCheckouts(ctx, p, root)
		if ok != want || ok && !sameRoutingCheckouts(got, expected) {
			t.Fatalf("cached checkouts = %#v, %v, want hit %v", got, ok, want)
		}
	}
	check(true)
	// A newly selected Git installation may have different configuration roots.
	shadow := filepath.Join(bin, "git")
	if err := os.Symlink("/bin/false", shadow); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(shadow); err != nil {
		t.Fatal(err)
	}
	check(true)
	linked := filepath.Join(canonical(t, t.TempDir()), "linked")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	// The reader follows a change of the registry without Git.
	check(true)
}

// A cgo navigation request revalidates the same linked checkout three times.
// A changed Git configuration must put those checks back through system Git.
func TestCgoRevalidationUsesGitProofUntilConfigurationChanges(t *testing.T) {
	testdir.UseHome(t, t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin:"+os.Getenv("PATH"))
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	root := repository(t)
	linked := filepath.Join(canonical(t, t.TempDir()), "linked")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: program, CGO: "1", GOWORK: "off"}
	ctx := t.Context()
	bound, err := r.ResolveIndexed(ctx, p, linked, "", "backend")
	if err != nil {
		t.Fatal(err)
	}
	var gitCalls int
	run := r.Run
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if executable == "/usr/bin/git" {
			gitCalls++
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	for range 3 {
		if err := r.Revalidate(ctx, p, bound, "backend"); err != nil {
			t.Fatal(err)
		}
	}
	if gitCalls != 0 {
		t.Fatalf("warm cgo navigation started Git %d times", gitCalls)
	}
	gitCommand(t, root, "config", "user.name", "Updated Fixture")
	if err := r.Revalidate(ctx, p, bound, "backend"); err != nil {
		t.Fatal(err)
	}
	if gitCalls == 0 {
		t.Fatal("changed Git configuration did not trigger fresh discovery")
	}
}
