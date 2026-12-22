package localipc

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestDialCreatesNoDirectory(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	dir := filepath.Join(base, "missing", "runtime")
	conn, err := Dial(t.Context(), filepath.Join(dir, "service.sock"))
	c.Assert(conn, qt.IsNil)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	_, err = os.Lstat(filepath.Dir(dir))
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}
