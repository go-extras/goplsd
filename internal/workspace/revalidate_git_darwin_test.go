package workspace

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func TestBoundGitAnchorUsesTwoConcurrentObservations(t *testing.T) {
	c := qt.New(t)
	r := testResolver(t)
	_, program := testDirectSDK(t, r)
	main := repository(t)
	linked := filepath.Join(t.TempDir(), "linked")
	gitCommand(t, main, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, main)
	p.Profiles["default"] = project.Profile{Go: program, GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	bound, err := r.ResolveIndexed(t.Context(), p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(bound.evidence, qt.IsNotNil)
	c.Assert(bound.evidence.gitAnchor.path, qt.Equals, filepath.Join(p.ResolvedRoot, ".git"))

	run := r.Run
	entered := make(chan string, 2)
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var commonCalls atomic.Int32
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if arguments[0] == "rev-parse" && len(arguments) == 3 && arguments[2] == "--git-common-dir" {
			commonCalls.Add(1)
		}
		if arguments[0] == "worktree" || arguments[0] == "rev-parse" && len(arguments) == 5 {
			select {
			case entered <- arguments[0]:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	done := make(chan error, 1)
	go func() { done <- r.Revalidate(ctx, p, bound, "backend") }()
	observed := make([]string, 0, 2)
	for range 2 {
		select {
		case name := <-entered:
			observed = append(observed, name)
		case <-ctx.Done():
		}
	}
	close(release)
	c.Assert(<-done, qt.IsNil)
	c.Check(observed, qt.ContentEquals, []string{"worktree", "rev-parse"})
	c.Check(commonCalls.Load(), qt.Equals, int32(0))
	r.Run = run

	t.Run("nested checkout invalidates the outer binding", func(t *testing.T) {
		c := qt.New(t)
		nested := filepath.Join(linked, "nested")
		gitCommand(t, main, "worktree", "add", "--detach", nested, "HEAD")
		defer gitCommand(t, main, "worktree", "remove", nested)
		c.Check(code(t, r.Revalidate(t.Context(), p, bound, "backend")), qt.Equals, contract.CodeStaleGeneration)
	})
	t.Run("a moved worktree cannot reuse the old path", func(t *testing.T) {
		c := qt.New(t)
		moved := filepath.Join(t.TempDir(), "moved")
		gitCommand(t, main, "worktree", "move", linked, moved)
		defer gitCommand(t, main, "worktree", "move", moved, linked)
		c.Check(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNotNil)
		c.Check(bound.evidence.gitAnchor.checkoutCurrent(t.Context(), r, p, bound.Checkout, bound.Root), qt.IsFalse)
	})

	t.Run("cancel joins both Git reads", func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		entered := make(chan struct{}, 2)
		var stopped atomic.Int32
		r.Run = func(ctx context.Context, _ string, _ string, _ []string, _ []string) ([]byte, error) {
			entered <- struct{}{}
			<-ctx.Done()
			stopped.Add(1)
			return nil, ctx.Err()
		}
		defer func() { r.Run = run }()
		done := make(chan error, 1)
		go func() { done <- r.Revalidate(ctx, p, bound, "backend") }()
		for range 2 {
			select {
			case <-entered:
			case <-ctx.Done():
			}
		}
		cancel()
		c.Check(code(t, <-done), qt.Equals, contract.CodeCancelled)
		c.Check(stopped.Load(), qt.Equals, int32(2))
	})

	t.Run("git marker changes between the two observations", func(t *testing.T) {
		c := qt.New(t)
		path := filepath.Join(bound.Root, ".git")
		info, err := os.Stat(path)
		c.Assert(err, qt.IsNil)
		// #nosec G304 -- This test owns the linked checkout and its Git marker.
		original, err := os.ReadFile(path)
		c.Assert(err, qt.IsNil)
		changed := append([]byte(nil), original...)
		changed[0] = 'x'
		membershipDone := make(chan struct{})
		var firstMembership, firstListing atomic.Bool
		var fallback atomic.Int32
		r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
			if arguments[0] == "rev-parse" && len(arguments) == 3 && arguments[2] == "--git-common-dir" {
				fallback.Add(1)
			}
			if arguments[0] == "rev-parse" && len(arguments) == 5 && !firstMembership.Swap(true) {
				data, err := run(ctx, executable, directory, environment, arguments)
				close(membershipDone)
				return data, err
			}
			if arguments[0] == "worktree" && !firstListing.Swap(true) {
				select {
				case <-membershipDone:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				// #nosec G703 -- Only the fixture-owned linked Git marker is written.
				if err := os.WriteFile(path, changed, 0o600); err != nil {
					return nil, err
				}
				// #nosec G703 -- Restore the fixture bytes before listing.
				if err := os.WriteFile(path, original, 0o600); err != nil {
					return nil, err
				}
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					return nil, err
				}
			}
			return run(ctx, executable, directory, environment, arguments)
		}
		defer func() { r.Run = run }()
		c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
		if calls := fallback.Load(); calls != 1 {
			t.Errorf("marker rewrite selected %d ordinary common-dir calls, want 1", calls)
		}
	})

	// An override that points to the same common directory still uses ordinary
	// discovery. The old evidence cannot prove this layout.
	c.Assert(os.WriteFile(filepath.Join(p.ResolvedRoot, ".git", "commondir"), []byte(".\n"), 0o600), qt.IsNil)
	t.Cleanup(func() { c.Check(os.Remove(filepath.Join(p.ResolvedRoot, ".git", "commondir")), qt.IsNil) })
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if arguments[0] == "rev-parse" && len(arguments) == 3 && arguments[2] == "--git-common-dir" {
			commonCalls.Add(1)
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
	c.Check(commonCalls.Load(), qt.Equals, int32(1))
}
