//go:build !windows

package project

import (
	"os"
	"testing"

	qt "github.com/frankban/quicktest"
)

func makePublicDirectory(t *testing.T, path string) {
	t.Helper()
	c := qt.New(t)
	// #nosec G302 -- This owned fixture must be rejected for non-owner access.
	c.Assert(os.Chmod(path, 0o755), qt.IsNil)
}
