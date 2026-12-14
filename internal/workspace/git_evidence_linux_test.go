package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGitEvidenceFollowsSystemGitSelectionAndWorktreeRegistry(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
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
	check(false)
}
