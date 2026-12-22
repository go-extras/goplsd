// Package testdir removes directories that tests keep outside of t.TempDir,
// usually because a socket path in them has to be short.
package testdir

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"syscall"
	"time"
)

const (
	patience         = 2 * time.Second
	sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION on Windows
)

// Remove is os.RemoveAll with the retries that t.TempDir has. Windows cannot
// delete a file while a scanner or an ending process has it open.
func Remove(dir string) error { return remove(dir, os.RemoveAll, runtime.GOOS == "windows") }

func remove(dir string, removeAll func(string) error, windows bool) error {
	deadline := time.Now().Add(patience)
	for wait := time.Millisecond; ; wait *= 2 {
		err := removeAll(dir)
		if err == nil || !windows || !errors.Is(err, fs.ErrPermission) && !errors.Is(err, sharingViolation) {
			return err
		}
		if time.Now().Add(wait).After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}
