//go:build unix

package workspace

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestInaccessibleGitMarkerDoesNotBecomeAGitlessCheckout(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory search permissions")
	}
	c := qt.New(t)
	root := t.TempDir()
	p := registration(t, root)
	c.Assert(os.Chmod(root, 0), qt.IsNil)
	// #nosec G302 -- Restore owner-only directory traversal for fixture cleanup.
	t.Cleanup(func() { c.Check(os.Chmod(root, 0o700), qt.IsNil) })
	_, err := testResolver(t).Discover(t.Context(), p)
	c.Assert(code(t, err), qt.Equals, contract.CodeUnavailableRoot)
}

func TestResolveScopesWorktreeAliasesByCanonicalPath(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	child := filepath.Join(root, "nested")
	alias := filepath.Join(canonical(t, t.TempDir()), "alias")
	gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
	c.Assert(os.Symlink(child, alias), qt.IsNil)
	p, r := registration(t, root), testResolver(t)
	run := r.Run
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		out, err := run(ctx, executable, directory, environment, arguments)
		if err == nil && arguments[0] == "worktree" {
			out = bytes.ReplaceAll(out, []byte("worktree "+child+"\x00"), []byte("worktree "+alias+"\x00"))
		}
		return out, err
	}
	outer, err := r.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(outer.ExcludedRoots, qt.DeepEquals, []string{child})
	inner, err := r.Resolve(t.Context(), p, alias, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(inner.Checkout.Root, qt.Equals, child)
	c.Assert(inner.Checkout.OriginalRoot, qt.Equals, alias)
}
