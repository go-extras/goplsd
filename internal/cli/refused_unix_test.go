//go:build unix

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/service"
)

// A router waits for a service that restarts, but not for a directory that the
// service refuses too.
func TestRefusedRuntimeDirectoryIsNotAnOutage(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	request := service.Request{Version: service.ProtocolVersion, Operation: "project.list"}

	open := filepath.Join(base, "open")
	c.Assert(os.Mkdir(open, 0o700), qt.IsNil)
	// #nosec G302 -- the test needs a directory with a mode that goplsd refuses.
	c.Assert(os.Chmod(open, 0o755), qt.IsNil)
	_, err = control(t.Context(), open, request)
	c.Assert(err, qt.ErrorMatches, "permission_denied: the runtime directory is not private.*")
	c.Assert(err, qt.Not(qt.ErrorIs), errNoService)
	refused, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(refused.Data().Code, qt.Equals, contract.CodePermissionDenied)

	private := filepath.Join(base, "private")
	c.Assert(os.Mkdir(private, 0o700), qt.IsNil)
	for _, dir := range []string{private, filepath.Join(base, "missing")} {
		_, err = control(t.Context(), dir, request)
		c.Assert(err, qt.ErrorIs, errNoService)
	}
}
