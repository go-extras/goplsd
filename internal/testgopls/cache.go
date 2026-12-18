// Package testgopls isolates tests that run gopls code from the user's gopls
// state.
package testgopls

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"
)

// RunWithCache runs a test binary's tests with a gopls file cache of their
// own and removes it afterward. Call it from TestMain.
//
// gopls reads GOPLSCACHE once per process, and its default is the user's
// cache directory. Without this, the embedded engine and the gopls processes
// that tests start write type-check results into the developer's cache, and
// a later run reads them from there instead of checking or sharing packages
// in memory, which some tests count. Child processes inherit the variable.
func RunWithCache(m *testing.M) int {
	dir, err := os.MkdirTemp("", "goplsd-test-gopls-cache-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "gopls cache:", err)
		return 1
	}
	if err := os.Setenv("GOPLSCACHE", dir); err != nil {
		fmt.Fprintln(os.Stderr, "gopls cache:", err)
		return 1
	}
	code := m.Run()
	if err := remove(dir); err != nil {
		fmt.Fprintln(os.Stderr, "remove the gopls cache:", err)
		return max(code, 1)
	}
	return code
}

// remove deletes dir. gopls can finish a cache write in the background after
// a session ends, and the write creates the directory again, so removal is
// retried for a while.
func remove(dir string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := os.RemoveAll(dir)
		if _, statErr := os.Stat(dir); err == nil && errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.Join(err, fmt.Errorf("%s still exists", dir))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
