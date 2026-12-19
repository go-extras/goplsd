//go:build darwin || linux

package workspace

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// primeSystemGit runs Apple's Git shim once under the test's HOME and PATH.
// On a fresh CI runner the shim's first developer directory lookup can exceed
// the 10-second limit of the fixture and resolver commands, which stay
// unchanged. These tests verify the resolver, not that lookup.
func primeSystemGit(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	start := time.Now()
	output, err := exec.CommandContext(ctx, "/usr/bin/git", "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("/usr/bin/git --version: %v: %s", err, output)
	}
	t.Logf("Apple Git shim lookup took %s", time.Since(start).Round(time.Millisecond))
}

func TestGitEvidenceAvoidsWarmGitSubprocesses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := repository(t)
	linked := filepath.Join(canonical(t, t.TempDir()), "linked")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin")
	primeSystemGit(t)
	r := NewResolver("", os.Environ())
	expected, err := r.discover(t.Context(), p, checkoutScope{target: linked, includeNested: true})
	if err != nil {
		t.Fatal(err)
	}
	evidence := r.captureGitEvidence(t.Context(), p, linked, expected)
	if evidence == nil {
		t.Fatal("ordinary owned worktree layout did not produce Git evidence")
	}

	var gitCalls int
	run := r.Run
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if executable == "/usr/bin/git" {
			gitCalls++
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	got, ok := r.cachedGitCheckouts(t.Context(), p, linked)
	if !ok || !sameRoutingCheckouts(got, expected) {
		t.Fatalf("in-process projection = %#v, %v; want %#v", got, ok, expected)
	}
	if gitCalls != 0 {
		t.Fatalf("warm in-process projection launched Git %d times", gitCalls)
	}
}

func TestGitEvidenceReusesRepositoryProofAcrossWorktrees(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := repository(t)
	first := filepath.Join(canonical(t, t.TempDir()), "first")
	second := filepath.Join(canonical(t, t.TempDir()), "second")
	gitCommand(t, root, "worktree", "add", "--detach", first, "HEAD")
	gitCommand(t, root, "worktree", "add", "--detach", second, "HEAD")
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin")
	primeSystemGit(t)
	r := NewResolver("", os.Environ())
	firstExpected, err := r.discover(t.Context(), p, checkoutScope{target: first, includeNested: true})
	if err != nil {
		t.Fatal(err)
	}
	firstEvidence := r.captureGitEvidence(t.Context(), p, first, firstExpected)
	if firstEvidence == nil {
		t.Fatal("first worktree did not produce Git evidence")
	}
	secondExpected, err := r.discover(t.Context(), p, checkoutScope{target: second, includeNested: true})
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
	secondEvidence := r.captureGitEvidence(t.Context(), p, second, secondExpected)
	if secondEvidence != firstEvidence {
		t.Fatal("worktrees did not share the immutable repository proof")
	}
	if gitCalls != 0 {
		t.Fatalf("cached repository proof launched Git %d times", gitCalls)
	}
}

func TestGitEvidenceForgetsRemovedWorktrees(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := repository(t)
	kept := filepath.Join(canonical(t, t.TempDir()), "kept")
	removed := filepath.Join(canonical(t, t.TempDir()), "removed")
	gitCommand(t, root, "worktree", "add", "--detach", kept, "HEAD")
	gitCommand(t, root, "worktree", "add", "--detach", removed, "HEAD")
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin")
	primeSystemGit(t)
	r := NewResolver("", os.Environ())
	expected, err := r.discover(t.Context(), p, checkoutScope{target: kept, includeNested: true})
	if err != nil {
		t.Fatal(err)
	}
	evidence := r.captureGitEvidence(t.Context(), p, kept, expected)
	if evidence == nil {
		t.Fatal("ordinary owned worktree layout did not produce Git evidence")
	}
	if _, ok := r.cachedGitCheckouts(t.Context(), p, removed); !ok {
		t.Fatal("second worktree was not bound to the repository proof")
	}
	gitCommand(t, root, "worktree", "remove", "--force", removed)

	r.ForgetRemovedRoots()
	evidence.mu.RLock()
	targets := slices.Sorted(maps.Keys(evidence.bindings))
	evidence.mu.RUnlock()
	if !slices.Equal(targets, []string{kept}) {
		t.Fatalf("bindings after removal = %q; want only %q", targets, kept)
	}
}

func TestGitEvidenceDetectsConfigurationAndTopologyChanges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := repository(t)
	linked := filepath.Join(canonical(t, t.TempDir()), "linked")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin")
	primeSystemGit(t)
	r := NewResolver("", os.Environ())
	expected, err := r.discover(t.Context(), p, checkoutScope{target: linked, includeNested: true})
	if err != nil {
		t.Fatal(err)
	}
	// An older file is compared by time and size only. A time in the future
	// keeps the file young however long the steps before the check take.
	config := filepath.Join(root, ".git", "config")
	young := time.Now().Add(time.Hour)
	if err := os.Chtimes(config, young, young); err != nil {
		t.Fatal(err)
	}
	evidence := r.captureGitEvidence(t.Context(), p, linked, expected)
	if evidence == nil {
		t.Fatal("ordinary owned worktree layout did not produce Git evidence")
	}
	// #nosec G304 -- config is inside the owned temporary repository.
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(config)
	if err != nil {
		t.Fatal(err)
	}
	changed := slices.Clone(original)
	changed[len(changed)-1] ^= 1
	// #nosec G703 -- config is inside the owned temporary repository.
	if err := os.WriteFile(config, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(config, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got, ok := evidence.checkouts(t.Context(), p, linked); ok || got != nil {
		t.Fatalf("same-size, same-mtime Git config retained evidence: %#v, %v", got, ok)
	}
	// #nosec G703 -- config is inside the owned temporary repository.
	if err := os.WriteFile(config, original, 0o600); err != nil {
		t.Fatal(err)
	}
	evidence = r.captureGitEvidence(t.Context(), p, linked, expected)
	if evidence == nil {
		t.Fatal("restored layout did not produce fresh Git evidence")
	}
	if err := os.Remove(filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	if got, ok := evidence.checkouts(t.Context(), p, linked); ok || got != nil {
		t.Fatalf("missing reciprocal marker retained evidence: %#v, %v", got, ok)
	}
}

func TestGitConfigOriginsRejectsRoutingOverrides(t *testing.T) {
	base := "local\x00file:/repo/.git/config\x00core.bare\nfalse\x00"
	origins, ok := gitConfigOrigins("/repo", []byte(base))
	if !ok || !slices.Equal(origins, []string{"/repo/.git/config"}) {
		t.Fatalf("ordinary config = %q, %v", origins, ok)
	}
	for _, key := range []string{"include.path", "includeIf.gitdir:/repo.path", "core.worktree", "extensions.worktreeConfig"} {
		entry := "local\x00file:/repo/.git/config\x00" + key + "\nvalue\x00"
		t.Run(strings.ReplaceAll(key, "/", "_"), func(t *testing.T) {
			if _, ok := gitConfigOrigins("/repo", []byte(entry)); ok {
				t.Fatalf("accepted routing override %q", key)
			}
		})
	}
}

func TestGitFileProofUsesOwnerMtimeSizePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	writeFixture(t, path, "first\n")
	old := time.Now().Add(-3 * time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	proof, missing, ok := captureGitFile(t.Context(), path)
	if missing || !ok {
		t.Fatalf("old proof = %#v, missing=%v, ok=%v", proof, missing, ok)
	}
	writeFixture(t, path, "other\n")
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if !proof.matches(t.Context(), time.Now()) {
		t.Fatal("same-size, same-mtime change is outside the supported contract")
	}

	young := time.Now()
	if err := os.Chtimes(path, young, young); err != nil {
		t.Fatal(err)
	}
	proof, missing, ok = captureGitFile(t.Context(), path)
	if missing || !ok {
		t.Fatalf("young proof = %#v, missing=%v, ok=%v", proof, missing, ok)
	}
	writeFixture(t, path, "third\n")
	if err := os.Chtimes(path, young, young); err != nil {
		t.Fatal(err)
	}
	if proof.matches(t.Context(), time.Now()) {
		t.Fatal("young same-stat file was not reread")
	}
}
