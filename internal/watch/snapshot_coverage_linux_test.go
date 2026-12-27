//go:build linux

package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

// journalSupported reports whether this system can keep a journal of root. It
// needs fanotify file marks, which containers often deny.
func journalSupported(t *testing.T, root string) bool {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe.go")
	write(t, probe, "package probe\n")
	// #nosec G304 -- The test owns the file created above.
	file, err := os.Open(probe)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close() //nolint:errcheck // A read-only descriptor has nothing to flush.
	marked := false
	if files := newFanotifyFileJournal(1, nil); files != nil {
		marked = files.supports(root) && files.mark(files.group.fd, unix.FAN_MARK_ADD, snapshotFanotifyMask, int(file.Fd()), "") == nil
		if err := files.close(); err != nil {
			t.Fatal(err)
		}
	}
	if !marked && os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
		t.Fatal("required fanotify inode marks were unavailable")
	}
	return marked && snapshotJournalFilesystem(root)
}

func requireCoveredJournal(t *testing.T, options Options) (Snapshot, *SnapshotJournal) {
	t.Helper()
	c := qt.New(t)
	snapshot, journal, err := ScanTracked(t.Context(), options, Snapshot{})
	c.Assert(err, qt.IsNil)
	if journal == nil && !journalSupported(t, options.Roots[0]) {
		t.Skip("filesystem is outside Linux journal qualification")
	}
	c.Assert(journal, qt.IsNotNil)
	t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
	return snapshot, journal
}

func TestTrackedScanDiscardsInventoryAfterObservedChange(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	journal := new(journalSetup).open(options)
	if journal == nil && !journalSupported(t, root) {
		t.Skip("filesystem is outside Linux journal qualification")
	}
	c.Assert(journal, qt.IsNotNil)
	t.Cleanup(func() { c.Check(journal.close(), qt.IsNil) })
	tentative, err := scan(t.Context(), options, Snapshot{}, journal, reuseUnchangedSnapshot)
	c.Assert(err, qt.IsNil)
	c.Assert(journal.hasCoverage(), qt.IsTrue)
	added := filepath.Join(root, "added.go")
	write(t, added, "package added\n")
	result, retained, err := finishTrackedScan(t.Context(), options, Snapshot{}, tentative, journal)
	c.Assert(err, qt.IsNil)
	c.Check(retained, qt.IsNil)
	c.Check(result.Revision, qt.Not(qt.Equals), tentative.Revision)
	_, present := result.Entries[added]
	c.Check(present, qt.IsTrue)
}

func bindCoverageFixture(t *testing.T, source, target string) {
	t.Helper()
	err := unix.Mount(source, target, "", unix.MS_BIND, "")
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		t.Skip("the test process lacks mount permission")
	}
	qt.New(t).Assert(err, qt.IsNil)
}

// A mount below a root fails the journal while it hides entries. One that is
// gone again by the check changed nothing a finished journal recorded, since
// its marks follow inodes. The first check after the journal's own scan also
// compares the paths with the marked inodes.
func TestSnapshotJournalDescendantMountChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transient bool
		scanning  bool
		current   bool
	}{
		{name: "active mount"},
		{name: "mount removed before check", transient: true, current: true},
		{name: "mount removed before the first check", transient: true, scanning: true, current: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			masked := filepath.Join(root, "nested")
			c.Assert(os.Mkdir(masked, 0o700), qt.IsNil)
			_, journal := requireCoveredJournal(t, testOptions(root))
			if tc.scanning {
				journal.platform.mu.Lock()
				journal.platform.settled = false
				journal.platform.mu.Unlock()
			}
			replacement := t.TempDir()
			bindCoverageFixture(t, replacement, masked)
			if tc.transient {
				c.Assert(unix.Unmount(masked, unix.MNT_DETACH), qt.IsNil)
			} else {
				t.Cleanup(func() { c.Check(unix.Unmount(masked, unix.MNT_DETACH), qt.IsNil) })
			}
			current, err := journal.Current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Check(current, qt.Equals, tc.current)
		})
	}
}

// A mount that hid a directory from the journal's own scan is gone by the first
// check. The mount table is the same as before, but the scan has recorded the
// files of the other directory.
func TestMountDuringAScanDiscardsWhatItShowed(t *testing.T) {
	c := qt.New(t)
	root, other := t.TempDir(), t.TempDir()
	masked := filepath.Join(root, "nested")
	c.Assert(os.Mkdir(masked, 0o700), qt.IsNil)
	write(t, filepath.Join(masked, "own.go"), "package own\n")
	write(t, filepath.Join(other, "other.go"), "package other\n")
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	journal := new(journalSetup).open(options)
	if journal == nil && !journalSupported(t, root) {
		t.Skip("filesystem is outside Linux journal qualification")
	}
	c.Assert(journal, qt.IsNotNil)
	t.Cleanup(func() { c.Check(journal.close(), qt.IsNil) })
	bindCoverageFixture(t, other, masked)
	tentative, err := scan(t.Context(), options, Snapshot{}, journal, reuseUnchangedSnapshot)
	c.Check(err, qt.IsNil)
	c.Assert(unix.Unmount(masked, unix.MNT_DETACH), qt.IsNil)
	_, hidden := tentative.Entries[filepath.Join(masked, "other.go")]
	c.Assert(hidden, qt.IsTrue)
	c.Assert(journal.hasCoverage(), qt.IsTrue)
	result, retained, err := finishTrackedScan(t.Context(), options, Snapshot{}, tentative, journal)
	c.Assert(err, qt.IsNil)
	c.Assert(retained, qt.IsNil)
	want, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(result.Entries, qt.DeepEquals, want.Entries)
}

func TestSnapshotJournalDeclinesUnsupportedDirectoryAndFileMounts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mountFile bool
	}{
		{name: "directory mount"},
		{name: "file mount", mountFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			if !journalSupported(t, root) {
				t.Skip("filesystem is outside Linux journal qualification")
			}
			mount := filepath.Join(root, "mounted")
			if tc.mountFile {
				mount = t.TempDir()
			} else {
				c.Assert(os.Mkdir(mount, 0o700), qt.IsNil)
			}
			err := unix.Mount("none", mount, "ramfs", 0, "")
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENODEV) {
				t.Skip("the test process cannot mount ramfs")
			}
			c.Assert(err, qt.IsNil)
			t.Cleanup(func() { c.Check(unix.Unmount(mount, unix.MNT_DETACH), qt.IsNil) })
			source := filepath.Join(mount, "source.go")
			write(t, source, "package mounted\n")
			selected := source
			if tc.mountFile {
				selected = filepath.Join(root, "source.go")
				write(t, selected, "package prior\n")
				bindCoverageFixture(t, source, selected)
				t.Cleanup(func() { c.Check(unix.Unmount(selected, unix.MNT_DETACH), qt.IsNil) })
			}
			options, err := Pin(testOptions(root))
			c.Assert(err, qt.IsNil)
			if !tc.mountFile {
				platform := new(journalSetup).open(options)
				c.Assert(platform, qt.IsNotNil)
				t.Cleanup(func() { c.Check(platform.close(), qt.IsNil) })
				platform.watchDirectory(mount)
				c.Check(platform.hasCoverage(), qt.IsFalse)
			}
			want, portableErr := Scan(t.Context(), options)
			snapshot, journal, err := ScanTracked(t.Context(), options, Snapshot{})
			if journal != nil {
				t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
			}
			c.Check(journal, qt.IsNil)
			if portableErr != nil {
				c.Assert(tc.mountFile, qt.IsFalse)
				assertCode(t, portableErr, contract.CodeUnavailableRoot)
				assertCode(t, err, contract.CodeUnavailableRoot)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Check(snapshot.Revision, qt.Equals, want.Revision)
			_, present := snapshot.Entries[selected]
			c.Check(present, qt.IsTrue)
		})
	}
}

func TestSnapshotRevalidationRejectsChangedReadLease(t *testing.T) {
	c := qt.New(t)
	file, err := os.CreateTemp(t.TempDir(), "read-lease")
	c.Assert(err, qt.IsNil)
	name := file.Name()
	c.Assert(file.Close(), qt.IsNil)
	// #nosec G304 -- The test owns the file created above.
	lease, err := os.Open(name)
	c.Assert(err, qt.IsNil)
	if !leaseSnapshotFile(lease) {
		c.Assert(lease.Close(), qt.IsNil)
		t.Skip("filesystem does not support a read lease")
	}
	current, err := revalidateSnapshotOpens(t.Context(), map[int]int{1: 1}, map[int]snapshotFileProof{1: {}},
		func(context.Context, snapshotFileProof) (*os.File, error) { return lease, nil }, func() (map[int]int, bool, error) {
			_, err := unix.FcntlInt(lease.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
			return map[int]int{1: 1}, false, err
		})
	c.Assert(err, qt.IsNil)
	c.Check(current, qt.IsFalse)
}

func TestSnapshotJournalCoversFilteredExplicitFileAncestors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present bool
	}{
		{name: "existing file", present: true},
		{name: "missing file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			parent := filepath.Join(root, "ignored", "nested")
			c.Assert(os.MkdirAll(parent, 0o700), qt.IsNil)
			file := filepath.Join(parent, "go.mod")
			if tc.present {
				write(t, file, "module example.test/original\n")
			}
			options := testOptions(root)
			options.Files, options.Filters = []string{file}, []string{"-ignored"}
			_, journal := requireCoveredJournal(t, options)
			c.Assert(os.Rename(parent, filepath.Join(t.TempDir(), "previous")), qt.IsNil)
			c.Assert(os.Mkdir(parent, 0o700), qt.IsNil)
			write(t, file, "module example.test/changed\n")
			requireSnapshotJournalChange(t, journal)
		})
	}
}

func TestSnapshotJournalDeclinesProviderEntryAliases(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	candidate := filepath.Join(root, "candidate")
	target := filepath.Join(root, "ignored", "target")
	c.Assert(os.MkdirAll(target, 0o700), qt.IsNil)
	c.Assert(os.Mkdir(candidate, 0o700), qt.IsNil)
	c.Assert(os.Symlink(filepath.Join("..", "ignored", "target"), filepath.Join(candidate, "provider.go")), qt.IsNil)
	options := testOptions(root)
	options.GoCandidates, options.Filters = []string{candidate}, []string{"-candidate", "-ignored"}
	before, journal, err := ScanTracked(t.Context(), options, Snapshot{})
	c.Assert(err, qt.IsNil)
	if journal != nil {
		t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
	}
	c.Assert(journal, qt.IsNil)
	c.Assert(os.Remove(target), qt.IsNil)
	write(t, target, "package provider\n")
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(after.Revision, qt.Not(qt.Equals), before.Revision)
}
