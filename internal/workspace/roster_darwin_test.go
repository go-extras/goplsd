package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
)

func TestWarmAppleGitRoster(t *testing.T) {
	goexe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	testdir.UseHome(t, t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin")
	r := NewResolver(goexe, os.Environ())
	root := repository(t)
	linked := filepath.Join(canonical(t, t.TempDir()), "second checkout")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{Go: goexe, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}

	ctx := t.Context()
	bound, err := r.ResolveIndexed(ctx, p, linked, "", "backend")
	if err != nil || bound.evidence == nil {
		t.Fatalf("initial indexed binding: %v", err)
	}
	// This test isolates the subprocess-backed fallback. The in-process reader
	// has separate topology and configuration tests.
	bound.evidence.git = nil

	var calls []string
	var omitSetup, mutateAfterList bool
	run := r.Run
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if exe == "/usr/bin/git" {
			calls = append(calls, strings.Join(args, " "))
			if omitSetup {
				env = slices.DeleteFunc(slices.Clone(env), func(k string) bool { return strings.HasPrefix(k, "GIT_TRACE_") })
			}
		}
		row, err := run(ctx, exe, dir, env, args)
		if mutateAfterList && exe == "/usr/bin/git" && args[0] == "worktree" {
			mutateAfterList = false
			gitCommand(t, root, "config", "extensions.worktreeConfig", "true")
			gitCommand(t, linked, "config", "--worktree", "core.worktree", root)
		}
		return row, err
	}
	list := "worktree list --porcelain -z"
	common := "rev-parse --path-format=absolute --git-common-dir"
	membership := "rev-parse --path-format=absolute --show-toplevel --git-common-dir --absolute-git-dir"
	// Some hosts deny Git's access to /dev/fd/1. Detect that independently
	// with a direct CLI command so the real unsupported route is also tested.
	wantCalls := []string{list, common, list, membership}
	probe, err := run(ctx, "/usr/bin/git", root, append(environmentList(r.baseEnvironment()),
		"GIT_TRACE_BARE=1", "GIT_TRACE_SETUP=/dev/fd/1"), []string{"worktree", "list", "--porcelain", "-z"})
	if err == nil && strings.HasPrefix(string(probe), "setup: git_dir: .git\nsetup: git_common_dir: .git\nsetup: worktree: "+root+"\nsetup: cwd: "+root+"\nsetup: prefix: (null)\nworktree ") {
		wantCalls = []string{list, membership}
	}
	omittedCalls := []string{list, common, list, membership}
	if err == nil && !strings.HasPrefix(string(probe), "setup: git_dir: ") && strings.Contains(string(probe), "worktree ") {
		// The first probe also establishes the host's missing capability.
		omittedCalls = []string{common, list, membership}
	}
	for _, tc := range []struct {
		name      string
		omitSetup bool
		want      []string
	}{
		{"main checkout", false, wantCalls},
		{"Git omits setup", true, omittedCalls},
		{"known unavailable", false, []string{common, list, membership}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			omitSetup, calls = tc.omitSetup, nil
			if err := r.Revalidate(ctx, p, bound, "backend"); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, tc.want) {
				t.Fatalf("Git calls = %q, want %q", calls, tc.want)
			}
		})
	}
	r.gitSetupUnavailable.Store(false)
	omitSetup, mutateAfterList = false, true
	got := r.Revalidate(ctx, p, bound, "backend")
	ordinary := bound
	ordinary.evidence = nil
	want := r.Revalidate(ctx, p, ordinary, "backend")
	if mutateAfterList || got == nil || want == nil || code(t, got) != code(t, want) {
		t.Fatalf("redirect after enumeration: warm=%v, fresh=%v", got, want)
	}
}

func TestWarmGitRosterRechecksPrimaryDirectory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(string, string) error
	}{
		{"redirected", os.Symlink},
		{"new incarnation", os.Rename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testdir.UseHome(t, t.TempDir())
			t.Setenv("PATH", "/usr/bin:/bin")
			r := NewResolver("", os.Environ())
			root := repository(t)
			other := repository(t)
			common := filepath.Join(root, ".git")
			previous := filepath.Join(root, "previous")
			run := r.Run
			r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
				data, err := run(ctx, exe, dir, env, args)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(common, previous); err != nil {
					t.Fatal(err)
				}
				if err := tc.replace(filepath.Join(other, ".git"), common); err != nil {
					t.Fatal(err)
				}
				return data, nil
			}
			data, _, err := r.mainCheckoutRoster(t.Context(), "/usr/bin/git", root, environmentList(r.baseEnvironment()))
			if err != nil || data != nil {
				t.Fatalf("replaced common directory yielded an accepted roster: err=%v", err)
			}
		})
	}
}
