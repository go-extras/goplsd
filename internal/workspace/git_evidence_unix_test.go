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

	"github.com/go-extras/goplsd/internal/testdir"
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
	testdir.UseHome(t, t.TempDir())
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
	testdir.UseHome(t, t.TempDir())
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

// This is the repository of a developer whose coding agents work in worktrees
// below the main checkout: a conditional include for a second identity, the
// worktreeConfig extension, a locked worktree, and one whose directory was
// deleted without "git worktree prune".
func TestGitEvidenceCoversRepositoriesOfCodingAgents(t *testing.T) {
	home := t.TempDir()
	testdir.UseHome(t, home)
	writeFixture(t, filepath.Join(home, ".gitconfig"), "[includeIf \"gitdir:~/work/\"]\n\tpath = ~/work/.gitconfig\n")
	root := repository(t)
	gitCommand(t, root, "config", "extensions.worktreeConfig", "true")
	worktrees := filepath.Join(root, ".claude", "worktrees")
	for _, name := range []string{"locked", "deleted", "plain"} {
		gitCommand(t, root, "worktree", "add", "--detach", filepath.Join(worktrees, name), "HEAD")
	}
	gitCommand(t, root, "worktree", "lock", "--reason", "agent", filepath.Join(worktrees, "locked"))
	if err := os.RemoveAll(filepath.Join(worktrees, "deleted")); err != nil {
		t.Fatal(err)
	}
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin:"+os.Getenv("PATH"))
	primeSystemGit(t)
	r := testResolver(t)
	resolved, err := r.ResolveSession(t.Context(), p, root, "", "backend")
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
	check := func(step string) {
		t.Helper()
		if err := r.Revalidate(t.Context(), p, resolved, "backend"); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if gitCalls != 0 {
			t.Fatalf("%s: the check started Git %d times", step, gitCalls)
		}
	}
	check("unchanged")
	gitCommand(t, root, "worktree", "add", "--detach", filepath.Join(worktrees, "added"), "HEAD")
	check("a worktree was added")
	gitCommand(t, root, "worktree", "remove", "--force", filepath.Join(worktrees, "plain"))
	check("a worktree was removed")
	gitCommand(t, root, "checkout", "-q", "-b", "other")
	check("a branch was switched")

	// Git rejects a repository with a damaged HEAD.
	head := filepath.Join(root, ".git", "HEAD")
	writeFixture(t, head, "not a head\n")
	if got, ok := r.cachedGitCheckouts(t.Context(), p, root); ok {
		t.Fatalf("a repository with a damaged HEAD kept its proof: %#v", got)
	}
	writeFixture(t, head, "ref: refs/heads/other\n")
	if _, ok := r.cachedGitCheckouts(t.Context(), p, root); !ok {
		t.Fatal("a repaired repository was not verified in process")
	}

	// The selected checkout itself is still verified.
	added := filepath.Join(worktrees, "added")
	if _, ok := r.cachedGitCheckouts(t.Context(), p, added); !ok {
		t.Fatal("a linked worktree was not verified in process")
	}
	writeFixture(t, filepath.Join(root, ".git", "worktrees", "added", "config.worktree"), "[core]\n\tworktree = /elsewhere\n")
	if got, ok := r.cachedGitCheckouts(t.Context(), p, added); ok {
		t.Fatalf("a worktree with its own layout kept its proof: %#v", got)
	}

	// Git reads an included file as soon as it exists.
	writeFixture(t, filepath.Join(home, "work", ".gitconfig"), "[user]\n")
	if got, ok := r.cachedGitCheckouts(t.Context(), p, root); ok {
		t.Fatalf("a new configuration file kept the proof: %#v", got)
	}
}

func TestValidGitHead(t *testing.T) {
	for content, want := range map[string]bool{
		"ref: refs/heads/main\n": true, "ref: refs/heads/feat/a-b.c": true, strings.Repeat("0a", 20) + "\n": true, strings.Repeat("0a", 32): true,
		"": false, "main\n": false, "ref: refs/": false, "ref: heads/main\n": false, "ref: refs/heads/a b\n": false,
		"ref: refs/heads/a\nref: refs/heads/b\n": false, strings.Repeat("0a", 19) + "\n": false, strings.Repeat("0g", 20): false,
	} {
		if got := validGitHead(content); got != want {
			t.Errorf("validGitHead(%q) = %v; want %v", content, got, want)
		}
	}
}

// A record can reach its worktree through a symbolic link. The path in the
// record then does not show that a target is inside this worktree, and the
// target would be taken for a part of the checkout around it.
func TestGitEvidenceRefusesARecordThroughALink(t *testing.T) {
	testdir.UseHome(t, t.TempDir())
	root := repository(t)
	physical := filepath.Join(root, "physical", "agent")
	gitCommand(t, root, "worktree", "add", "--detach", physical, "HEAD")
	p := registration(t, root)
	t.Setenv("PATH", "/usr/bin:/bin:"+os.Getenv("PATH"))
	primeSystemGit(t)
	r := testResolver(t)
	if _, err := r.ResolveSession(t.Context(), p, root, "", "backend"); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.cachedGitCheckouts(t.Context(), p, physical); !ok || got[0].Root != physical {
		t.Fatalf("checkouts = %#v, %v; want %s", got, ok, physical)
	}
	if err := os.Symlink(filepath.Join(root, "physical"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, ".git", "worktrees", "agent", "gitdir"), filepath.Join(root, "link", "agent", ".git")+"\n")
	for _, target := range []string{physical, root} {
		if got, ok := r.cachedGitCheckouts(t.Context(), p, target); ok {
			t.Fatalf("%s: a record through a link was accepted: %#v", target, got)
		}
	}
}

// The Go module of a project can be a directory of a larger repository.
func TestGitEvidenceCoversAModuleBelowTheRepositoryRoot(t *testing.T) {
	testdir.UseHome(t, t.TempDir())
	root := repository(t)
	module := filepath.Join(root, "services", "api")
	singleModule(t, module, "example.com/api")
	p := registration(t, module)
	t.Setenv("PATH", "/usr/bin:/bin:"+os.Getenv("PATH"))
	primeSystemGit(t)
	r := testResolver(t)
	resolved, err := r.ResolveSession(t.Context(), p, module, "", "backend")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := r.cachedGitCheckouts(t.Context(), p, module); !ok || got[0].Root != root || resolved.Checkout.Root != root {
		t.Fatalf("checkouts = %#v, %v; want only %s", got, ok, root)
	}
	// Git finds a repository between the module and the root first.
	gitCommand(t, filepath.Join(root, "services"), "init", "-q")
	if got, ok := r.cachedGitCheckouts(t.Context(), p, module); ok {
		t.Fatalf("a nearer repository was ignored: %#v", got)
	}
}

func TestGitEvidenceForgetsRemovedWorktrees(t *testing.T) {
	testdir.UseHome(t, t.TempDir())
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
	testdir.UseHome(t, t.TempDir())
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
	origins, ok := gitConfigOrigins("/repo", "/home", []byte(base))
	if !ok || !slices.Equal(origins, []string{"/repo/.git/config"}) {
		t.Fatalf("ordinary config = %q, %v", origins, ok)
	}
	// Git ignores the layout settings of a user's file and its includes. The
	// proof covers the files that extensions.worktreeConfig makes Git read.
	for _, entry := range []string{
		"global\x00file:/home/.gitconfig\x00includeif.gitdir:/work/**.path\n/home/work\x00",
		"system\x00file:/etc/gitconfig\x00include.path\n/etc/more\x00",
		"local\x00file:/repo/.git/config\x00extensions.worktreeconfig\ntrue\x00",
	} {
		if _, ok := gitConfigOrigins("/repo", "/home", []byte(base+entry)); !ok {
			t.Fatalf("rejected %q", entry)
		}
	}
	// The proof covers each included file, also one that does not exist yet.
	for value, want := range map[string]string{"/etc/more": "/etc/more", "~/work": "/home/work", "work": "/home/user/work",
		"~other/work": "", "%(prefix)/etc/more": "", "": ""} {
		entry := "global\x00file:/home/user/.gitconfig\x00include.path\n" + value + "\x00"
		origins, ok := gitConfigOrigins("/repo", "/home", []byte(entry))
		if ok != (want != "") || ok && !slices.Contains(origins, want) {
			t.Errorf("include of %q = %q, %v", value, origins, ok)
		}
	}
	for _, key := range []string{"include.path", "includeIf.gitdir:/repo.path", "core.worktree"} {
		entry := "local\x00file:/repo/.git/config\x00" + key + "\nvalue\x00"
		t.Run(strings.ReplaceAll(key, "/", "_"), func(t *testing.T) {
			if _, ok := gitConfigOrigins("/repo", "/home", []byte(entry)); ok {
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
