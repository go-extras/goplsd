//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestInotifyChangeSourceSignalsExistingAndNewDirectories(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	file := filepath.Join(root, "source.go")
	c.Assert(os.WriteFile(file, []byte("package source\n"), 0o600), qt.IsNil)
	source, err := NewChangeSource(Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(source.Close(), qt.IsNil) })

	c.Assert(os.WriteFile(file, []byte("package changed\n"), 0o600), qt.IsNil)
	waitForChange(t, source)

	directory := filepath.Join(root, "new", "nested")
	c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
	waitForChange(t, source)
	// The directory-create signal may be consumed before its recursive watches
	// are installed. The watcher installs them before publishing that signal.
	c.Assert(os.WriteFile(filepath.Join(directory, "new.go"), []byte("package nested\n"), 0o600), qt.IsNil)
	waitForChange(t, source)
}

func TestInotifyChangeSourceCloseJoinsReader(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	source, err := NewChangeSource(Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	c.Assert(source.Close(), qt.IsNil)
	_, open := <-source.Changes()
	c.Assert(open, qt.IsFalse)
	c.Assert(source.Close(), qt.IsNil)
}

func waitForChange(t *testing.T, source ChangeSource) {
	t.Helper()
	select {
	case _, open := <-source.Changes():
		qt.New(t).Assert(open, qt.IsTrue, qt.Commentf("source error: %v", source.Err()))
	case <-time.After(3 * time.Second):
		t.Fatal("filesystem change was not reported")
	}
}
