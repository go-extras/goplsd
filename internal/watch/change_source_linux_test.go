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
	waitForChange(t, source, func(batch ChangeBatch) bool {
		return !batch.Reconcile && hasPathChange(batch, file, ChangeModified)
	})

	directory := filepath.Join(root, "new", "nested")
	c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
	waitForChange(t, source, func(batch ChangeBatch) bool { return batch.Reconcile })
	// The directory-create signal may be consumed before its recursive watches
	// are installed. The watcher installs them before publishing that signal.
	created := filepath.Join(directory, "new.go")
	c.Assert(os.WriteFile(created, []byte("package nested\n"), 0o600), qt.IsNil)
	waitForChange(t, source, func(batch ChangeBatch) bool {
		return !batch.Reconcile && hasPathChange(batch, created, ChangeCreated)
	})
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

func BenchmarkInotifyChangeSourceExistingTreeArm(b *testing.B) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options := Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1}
	b.ReportAllocs()
	for b.Loop() {
		source, err := NewChangeSource(options)
		if err != nil {
			b.Fatal(err)
		}
		watcher, ok := source.(*inotifyChangeSource)
		if !ok {
			b.Fatal("unexpected Linux change source")
		}
		b.ReportMetric(float64(len(watcher.paths)), "watches")
		if err := source.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func waitForChange(t *testing.T, source ChangeSource, accept func(ChangeBatch) bool) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case _, open := <-source.Changes():
			qt.New(t).Assert(open, qt.IsTrue, qt.Commentf("source error: %v", source.Err()))
			if accept(source.Drain()) {
				return
			}
		case <-deadline.C:
			t.Fatal("filesystem change was not reported")
		}
	}
}

func hasPathChange(batch ChangeBatch, path string, mask ChangeMask) bool {
	for _, change := range batch.Changes {
		if change.Path == path && change.Mask&mask == mask {
			return true
		}
	}
	return false
}
