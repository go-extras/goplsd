//go:build linux

package watch

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestInotifyChangeSourceSignalsExistingAndNewDirectories(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	file := filepath.Join(root, "source.go")
	c.Assert(os.WriteFile(file, []byte("package source\n"), 0o600), qt.IsNil)
	source, err := NewChangeSource(t.Context(), Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(source.Close(), qt.IsNil) })

	c.Assert(os.WriteFile(file, []byte("package changed\n"), 0o600), qt.IsNil)
	waitForChange(t, source, func(batch ChangeBatch) bool {
		return !batch.Reconcile && hasPathChange(batch, file, ChangeModified)
	})

	parent := filepath.Join(root, "new")
	c.Assert(os.Mkdir(parent, 0o700), qt.IsNil)
	waitForChange(t, source, func(batch ChangeBatch) bool { return batch.Reconcile })
	directory := filepath.Join(parent, "nested")
	c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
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
	source, err := NewChangeSource(t.Context(), Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	c.Assert(source.Close(), qt.IsNil)
	_, open := <-source.Changes()
	c.Assert(open, qt.IsFalse)
	c.Assert(source.Close(), qt.IsNil)
}

func TestInotifyChangeSourcePrunesFilteredDirectories(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	ignored := filepath.Join(root, "ignored")
	c.Assert(os.Mkdir(ignored, 0o700), qt.IsNil)
	source, err := NewChangeSource(t.Context(), Options{Roots: []string{root}, Filters: []string{"-ignored"}, MaxFiles: 50, MaxBytes: 1024, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(source.Close(), qt.IsNil) })
	c.Assert(os.WriteFile(filepath.Join(ignored, "ignored.go"), []byte("package ignored\n"), 0o600), qt.IsNil)
	barrier := filepath.Join(root, "barrier.go")
	c.Assert(os.WriteFile(barrier, []byte("package watched\n"), 0o600), qt.IsNil)
	waitForChange(t, source, func(batch ChangeBatch) bool {
		for _, change := range batch.Changes {
			if Within(ignored, change.Path) {
				t.Fatalf("filtered path produced an advisory event: %q", change.Path)
			}
		}
		return hasPathChange(batch, barrier, ChangeCreated)
	})
}

func TestInotifyChangeSourceOverflowEndsStream(t *testing.T) {
	source := &inotifyChangeSource{journal: newChangeJournal(1)}
	var event [unix.SizeofInotifyEvent]byte
	binary.NativeEndian.PutUint32(event[0:4], ^uint32(0))
	binary.NativeEndian.PutUint32(event[4:8], unix.IN_Q_OVERFLOW)
	if source.consume(event[:]) || !source.Drain().Reconcile {
		t.Fatal("lost directory coverage did not end the stream with reconciliation")
	}
}

func BenchmarkInotifyChangeSourceExistingTreeArm(b *testing.B) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options := Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1}
	b.ReportAllocs()
	for b.Loop() {
		source, err := NewChangeSource(b.Context(), options)
		if err != nil {
			b.Fatal(err)
		}
		watcher, ok := source.(*inotifyChangeSource)
		if !ok {
			b.Fatal("unexpected Linux change source")
		}
		if err := source.Close(); err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(len(watcher.paths)), "watches")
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

func TestInotifyChangeSourceBoundsTraversedEntries(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "first.go"), "package a\n")
	write(t, filepath.Join(root, "second.go"), "package a\n")
	source, err := NewChangeSource(t.Context(), Options{Roots: []string{root}, MaxFiles: 1, MaxBytes: 1024, MaxRegistrations: 1})
	if source != nil {
		t.Cleanup(func() { c.Check(source.Close(), qt.IsNil) })
	}
	c.Check(source, qt.IsNil)
	c.Check(err, qt.ErrorIs, ErrChangeSourceUnavailable)
}

func TestInotifyChangeSourceEndsAfterMissingRearmDirectory(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(unix.Close(fd), qt.IsNil) })
	source := &inotifyChangeSource{ctx: t.Context(), fd: fd, journal: newChangeJournal(4),
		options: Options{Roots: []string{root}, MaxFiles: 4}, watches: map[int32]string{1: root}}
	const name = "missing\x00"
	var event [unix.SizeofInotifyEvent + len(name)]byte
	binary.NativeEndian.PutUint32(event[0:4], 1)
	binary.NativeEndian.PutUint32(event[4:8], unix.IN_MOVED_TO|unix.IN_ISDIR)
	binary.NativeEndian.PutUint32(event[12:16], uint32(len(name)))
	copy(event[unix.SizeofInotifyEvent:], name)
	c.Check(source.consume(event[:]), qt.IsFalse)
	c.Check(source.Drain().Reconcile, qt.IsTrue)
}

func TestInotifyChangeSourceSkipsLeftOutDirectories(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	directories := map[string]string{}
	for _, name := range []string{".cache", ".tools/gen", ".tools/other", ".named", "other", "pkg"} {
		directories[name] = filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(directories[name], 0o700), qt.IsNil)
	}
	write(t, filepath.Join(directories["other"], ".git"), worktreeMarker)
	source, err := NewChangeSource(t.Context(), Options{Roots: []string{root, directories[".tools/gen"]}, FilterRoot: root,
		Filters: []string{"+.named"}, MaxFiles: 50, MaxBytes: 1024, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(source.Close(), qt.IsNil) })
	linux, ok := source.(*inotifyChangeSource)
	c.Assert(ok, qt.IsTrue)
	for name, want := range map[string]bool{".cache": false, ".tools/gen": true, ".tools/other": false, ".named": true, "other": false, "pkg": true} {
		_, found := linux.paths[directories[name]]
		c.Check(found, qt.Equals, want, qt.Commentf("%s", name))
	}
}
