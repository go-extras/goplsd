//go:build linux

package watch

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// directoryObservation observes a scope as in a container that denies
// fanotify. It counts the walks and the new watches.
type directoryObservation struct {
	*snapshotObservationState
	t                *testing.T
	walks, installed int
}

func observeDirectories(t *testing.T, options Options) *directoryObservation {
	t.Helper()
	for _, root := range options.Roots {
		if !snapshotJournalFilesystem(root) {
			t.Skip("filesystem is outside Linux journal qualification")
		}
	}
	o := &directoryObservation{t: t}
	o.snapshotObservationState = &snapshotObservationState{options: options, onScan: func(Snapshot) { o.walks++ }}
	o.setup.allowDirectories()
	o.setup.files = func(int, func()) *fanotifyFileJournal { return nil }
	o.setup.install = func(fd int, path string, mask uint32) (int, error) {
		o.installed++
		return unix.InotifyAddWatch(fd, path, mask)
	}
	t.Cleanup(o.close)
	return o
}

func (o *directoryObservation) check() Snapshot {
	o.t.Helper()
	snapshot, err := o.scan(o.t.Context(), reuseCheckoutSnapshot)
	qt.New(o.t).Assert(err, qt.IsNil)
	return snapshot
}

// expire lets the time pass for which the watches suffice.
func (o *directoryObservation) expire() {
	o.journal.platform.walkedSince(time.Now().Add(-directoryWalkInterval))
}

func directoryFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, directory := range []string{"filtered/deep", "filtered/another", "nested/below"} {
		qt.New(t).Assert(os.MkdirAll(filepath.Join(root, directory), 0o700), qt.IsNil)
	}
	for _, name := range []string{"a.go", "b.go", "nested/below/c.go", "filtered/deep/target.txt", "filtered/another/target.txt"} {
		write(t, filepath.Join(root, name), "package same\n")
	}
	return root
}

func TestDirectoryWatchesReplaceWalks(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := directoryFixture(t)
	o := observeDirectories(t, testOptions(root))
	first := o.check()
	c.Assert(o.walks, qt.Equals, 1)
	c.Assert(fullScans(o.snapshotObservationState), qt.Equals, FullScansNoFileEvents)
	installed := o.installed
	c.Assert(installed > 5, qt.IsTrue, qt.Commentf("%d", installed))
	for range 3 {
		readElsewhere(t, filepath.Join(root, "a.go"))
		c.Assert(o.check().Revision, qt.Equals, first.Revision)
	}
	c.Assert(o.walks, qt.Equals, 1)

	// A walk that finds no change keeps the watches.
	o.expire()
	for range 3 {
		c.Assert(o.check().Revision, qt.Equals, first.Revision)
	}
	c.Assert(o.walks, qt.Equals, 2)
	c.Assert(o.installed, qt.Equals, installed)
	c.Assert(fullScans(o.snapshotObservationState), qt.Equals, FullScansNoFileEvents)
}

func TestDirectoryWatchesSeeChanges(t *testing.T) {
	t.Parallel()
	in := func(root, name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, test := range []struct {
		name   string
		change func(root string) error
	}{
		{"write", func(root string) error {
			return os.WriteFile(in(root, "nested/below/c.go"), []byte("package other\n"), 0o600)
		}},
		{"replacement", func(root string) error { return os.Rename(in(root, "a.go"), in(root, "nested/below/c.go")) }},
		{"truncation", func(root string) error { return os.Truncate(in(root, "a.go"), 3) }},
		{"new file", func(root string) error { return os.WriteFile(in(root, "nested/new.go"), nil, 0o600) }},
		{"new hard link", func(root string) error { return os.Link(in(root, "a.go"), in(root, "nested/a.go")) }},
		{"new directory", func(root string) error { return os.Mkdir(in(root, "nested/below/new"), 0o700) }},
		{"deleted file", func(root string) error { return os.Remove(in(root, "nested/below/c.go")) }},
		{"moved directory", func(root string) error { return os.Rename(in(root, "nested/below"), in(root, "nested/after")) }},
		{"mode", func(root string) error { return os.Chmod(in(root, "a.go"), 0o500) }}, // #nosec G302 -- The mode is what the test changes.
		{"target of a link", func(root string) error {
			return os.WriteFile(in(root, "filtered/deep/target.txt"), []byte("other"), 0o600)
		}},
		{"link on the way", func(root string) error {
			return errors.Join(os.WriteFile(in(root, "filtered/another/target.txt"), []byte("other"), 0o600),
				os.Symlink("another", in(root, "filtered/next")),
				os.Rename(in(root, "filtered/next"), in(root, "filtered/jump")))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := directoryFixture(t)
			symlink(t, "filtered/jump/target.txt", in(root, "file.txt"))
			symlink(t, "deep", in(root, "filtered/jump"))
			options := testOptions(root)
			options.Filters = []string{"-filtered"}
			o := observeDirectories(t, options)
			before := o.check()
			c.Assert(o.check().Revision, qt.Equals, before.Revision)
			c.Assert(o.walks, qt.Equals, 1)
			c.Assert(test.change(root), qt.IsNil)
			after := o.check()
			expected, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(after.Revision, qt.Equals, expected.Revision)
			c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
			c.Assert(o.walks, qt.Equals, 2)
			c.Assert(o.check().Revision, qt.Equals, expected.Revision)
			c.Assert(o.walks, qt.Equals, 2)
		})
	}
}

// The kernel does not report these writes to the watch of the directory. The
// next walk finds them.
func TestWalksFindWhatDirectoryWatchesMiss(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		write func(t *testing.T, path, content string) error
	}{
		{"hard link elsewhere", writeThroughLink},
		{"open mapping", writeThroughMapping},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := directoryFixture(t)
			o := observeDirectories(t, testOptions(root))
			before := o.check()
			c.Assert(test.write(t, filepath.Join(root, "a.go"), "package Same\n"), qt.IsNil)
			c.Assert(o.check().Revision, qt.Equals, before.Revision)
			o.expire()
			expected, err := Scan(t.Context(), o.options)
			c.Assert(err, qt.IsNil)
			c.Assert(expected.Revision, qt.Not(qt.Equals), before.Revision)
			for range 3 {
				c.Assert(o.check().Revision, qt.Equals, expected.Revision)
			}
			// The comparison found the write, and the new journal needs a scan.
			c.Assert(o.walks, qt.Equals, 3)
		})
	}
}

// A write that the directories miss can bring a new directory into the scope.
func TestWalksWatchNewDirectories(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := directoryFixture(t)
	data := filepath.Join(root, ".hidden", "data.txt")
	c.Assert(os.Mkdir(filepath.Dir(data), 0o700), qt.IsNil)
	write(t, data, "one")
	o := observeDirectories(t, testOptions(root))
	before := o.check()
	write(t, data, "two")
	c.Assert(o.check().Revision, qt.Equals, before.Revision)
	embed := "package same\n\nimport \"embed\"\n\n//go:embed all:.hidden\nvar data embed.FS\n"
	c.Assert(writeThroughLink(t, filepath.Join(root, "a.go"), embed), qt.IsNil)
	o.expire()
	embedded := o.check()
	c.Assert(embedded.Revision, qt.Not(qt.Equals), before.Revision)
	write(t, data, "three")
	expected, err := Scan(t.Context(), o.options)
	c.Assert(err, qt.IsNil)
	c.Assert(expected.Revision, qt.Not(qt.Equals), embedded.Revision)
	c.Assert(o.check().Revision, qt.Equals, expected.Revision)
}

func writeThroughLink(t *testing.T, path, content string) error {
	t.Helper()
	outside := filepath.Join(t.TempDir(), "outside.go")
	return errors.Join(os.Link(path, outside), os.WriteFile(outside, []byte(content), 0o600))
}

// writeThroughMapping keeps the mapping until the end of the test.
func writeThroughMapping(t *testing.T, path, content string) error {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- The test owns the file.
	if err != nil {
		return err
	}
	mapping, err := unix.Mmap(int(file.Fd()), 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	t.Cleanup(func() { qt.New(t).Check(unix.Munmap(mapping), qt.IsNil) })
	copy(mapping, content)
	return errors.Join(file.Close(), unix.Msync(mapping, unix.MS_SYNC))
}

// If the kernel refuses to mark the files, the next check relies on the
// directories. A minute later, the first change brings back the marks.
func TestDirectoryWatchesReplaceRefusedMarks(t *testing.T) {
	for _, refused := range []error{unix.ENOSPC, unix.EXDEV} {
		t.Run(refused.Error(), func(t *testing.T) {
			c := qt.New(t)
			root := directoryFixture(t)
			if !journalSupported(t, root) {
				t.Skip("the system cannot mark files")
			}
			o := observeDirectories(t, testOptions(root))
			o.setup.files = nil
			marks := 0
			o.setup.mark = func(int, uint, uint64, int, string) error { marks++; return refused }
			before := o.check()
			c.Assert(o.journal, qt.IsNil)
			for range 3 {
				c.Assert(o.check().Revision, qt.Equals, before.Revision)
			}
			c.Assert(o.walks, qt.Equals, 2)
			c.Assert(marks, qt.Equals, 1)
			c.Assert(o.journal.platform.files, qt.IsNil)
			c.Assert(fullScans(o.snapshotObservationState), qt.Equals, FullScansNoFileEvents)

			o.setup.mark = nil
			o.setup.marksAfter = time.Now()
			write(t, filepath.Join(root, "a.go"), "package other\n")
			o.check()
			c.Assert(o.journal.platform.files, qt.IsNotNil)
			c.Assert(fullScans(o.snapshotObservationState), qt.Equals, "")
		})
	}
}

// An exhausted quota is the reason only where the directories do not suffice.
func TestRefusedMarksKeepTheirReason(t *testing.T) {
	c := qt.New(t)
	root := directoryFixture(t)
	if !journalSupported(t, root) {
		t.Skip("the system cannot mark files")
	}
	options := testOptions(root)
	options.ShallowRoots = []string{t.TempDir()}
	o := observeDirectories(t, options)
	o.setup.files = nil
	marks := 0
	o.setup.mark = func(int, uint, uint64, int, string) error { marks++; return unix.ENOSPC }
	for range 3 {
		o.check()
		c.Assert(o.journal, qt.IsNil)
		c.Assert(fullScans(o.snapshotObservationState), qt.Equals, FullScansWatchLimit)
	}
	c.Assert(marks, qt.Equals, 1)
}

func TestScopesThatNeedFileMarks(t *testing.T) {
	t.Run("shallow root", func(t *testing.T) {
		c := qt.New(t)
		options := testOptions(directoryFixture(t))
		options.ShallowRoots = []string{t.TempDir()}
		o := observeDirectories(t, options)
		o.check()
		c.Assert(o.journal, qt.IsNil)
		c.Assert(o.installed, qt.Equals, 0)
	})
	// Writes through the mount are events of the directory of its source.
	t.Run("mounted file", func(t *testing.T) {
		c := qt.New(t)
		root := directoryFixture(t)
		source := filepath.Join(t.TempDir(), "source.go")
		write(t, source, "package mounted\n")
		target := filepath.Join(root, "nested", "below", "c.go")
		bindCoverageFixture(t, source, target)
		t.Cleanup(func() { c.Check(unix.Unmount(target, unix.MNT_DETACH), qt.IsNil) })
		o := observeDirectories(t, testOptions(root))
		o.check()
		c.Assert(o.journal, qt.IsNil)
		c.Assert(o.installed, qt.Equals, 0)
	})
	t.Run("file mounted later", func(t *testing.T) {
		c := qt.New(t)
		root := directoryFixture(t)
		source := filepath.Join(t.TempDir(), "source.go")
		write(t, source, "package mounted\n")
		o := observeDirectories(t, testOptions(root))
		before := o.check()
		target := filepath.Join(root, "nested", "below", "c.go")
		bindCoverageFixture(t, source, target)
		t.Cleanup(func() { c.Check(unix.Unmount(target, unix.MNT_DETACH), qt.IsNil) })
		c.Assert(o.check().Revision, qt.Not(qt.Equals), before.Revision)
		c.Assert(o.journal, qt.IsNil)
	})
}

// BenchmarkUnchangedCheckout has the size of a checkout with 8,000 Go files.
func BenchmarkUnchangedCheckout(b *testing.B) {
	root := b.TempDir()
	for directory := range 1000 {
		path := filepath.Join(root, strconv.Itoa(directory%30), strconv.Itoa(directory))
		if err := os.MkdirAll(path, 0o700); err != nil {
			b.Fatal(err)
		}
		for file := range 8 {
			name := filepath.Join(path, strconv.Itoa(file)+".go")
			if err := os.WriteFile(name, []byte("package p\n"), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(name, time.Time{}, time.Now().Add(-time.Hour)); err != nil {
				b.Fatal(err)
			}
		}
	}
	for _, directories := range []bool{false, true} {
		b.Run("directories="+strconv.FormatBool(directories), func(b *testing.B) {
			state := &snapshotObservationState{options: Options{Roots: []string{root}, MaxFiles: 20_000, MaxBytes: 1 << 20, MaxRegistrations: 8}}
			b.Cleanup(state.close)
			state.setup.files = func(int, func()) *fanotifyFileJournal { return nil }
			state.setup.directories = directories
			scan := func() {
				if _, err := state.scan(b.Context(), reuseCheckoutSnapshot); err != nil {
					b.Fatal(err)
				}
			}
			scan()
			processorTime := func() time.Duration {
				var usage unix.Rusage
				if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
					b.Fatal(err)
				}
				return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
			}
			before := processorTime()
			for b.Loop() {
				scan()
			}
			b.ReportMetric(float64((processorTime()-before).Microseconds())/float64(b.N), "cpu-µs/op")
		})
	}
}
