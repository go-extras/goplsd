package testdir

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestRemoveWaitsForOpenFilesOnWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		calls := 0
		failing := func(err error, times int) func(string) error {
			calls = 0
			return func(string) error {
				if calls++; calls <= times {
					return &fs.PathError{Op: "unlinkat", Path: "file", Err: err}
				}
				return nil
			}
		}
		for _, busy := range []error{fs.ErrPermission, sharingViolation} {
			c.Assert(remove("dir", failing(busy, 3), true), qt.IsNil)
			c.Assert(calls, qt.Equals, 4)
			c.Assert(remove("dir", failing(busy, 3), false), qt.ErrorIs, busy)
			c.Assert(calls, qt.Equals, 1)
		}
		c.Assert(remove("dir", failing(fs.ErrInvalid, 3), true), qt.ErrorIs, fs.ErrInvalid)
		c.Assert(calls, qt.Equals, 1)

		started := time.Now()
		c.Assert(remove("dir", failing(fs.ErrPermission, 1000), true), qt.ErrorIs, fs.ErrPermission)
		c.Assert(time.Since(started) <= patience, qt.IsTrue)
	})
}

func TestRemoveDeletesTheTree(t *testing.T) {
	c := qt.New(t)
	dir := filepath.Join(t.TempDir(), "runtime")
	c.Assert(os.MkdirAll(filepath.Join(dir, "session"), 0o700), qt.IsNil)
	c.Assert(Remove(dir), qt.IsNil)
	_, err := os.Lstat(dir)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	c.Assert(Remove(dir), qt.IsNil)
}
