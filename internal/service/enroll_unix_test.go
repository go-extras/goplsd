//go:build unix

package service

import (
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// A pipe where an SDK has a go.mod file does not block the registration.
func TestEnrollBesideAPipe(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	in := enrollFiles(t, map[string]string{
		"app/go.mod":     "module example.com/app\n\ngo 1.26.11\n",
		"src/README.txt": "",
	})
	c.Assert(unix.Mkfifo(filepath.Join(in("src"), "go.mod"), 0o600), qt.IsNil)
	s, _ := testService(t)
	added, err := s.Enroll(t.Context(), in("app"))
	c.Assert(err, qt.IsNil)
	c.Assert(added, qt.IsTrue)
}
