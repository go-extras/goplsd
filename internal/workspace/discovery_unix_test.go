//go:build unix

package workspace

import (
	"os"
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
