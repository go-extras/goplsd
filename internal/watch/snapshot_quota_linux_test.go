//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestSnapshotWatchQuota(t *testing.T) {
	for _, row := range []struct {
		name    string
		failure int
		err     error
		delayed bool
	}{
		{"root quota", 1, unix.ENOSPC, true},
		{"nested quota", 2, unix.ENOSPC, true},
		{"path disappeared", 2, unix.ENOENT, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			if !journalSupported(t, root) {
				t.Skip("filesystem is outside Linux journal qualification")
			}
			dir := filepath.Join(root, "nested")
			c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
			path := filepath.Join(dir, "source.go")
			write(t, path, "package before\n")
			state := &snapshotObservationState{options: testOptions(root)}
			t.Cleanup(state.close)
			calls := 0
			state.setup.install = func(fd int, path string, mask uint32) (int, error) {
				calls++
				if calls == row.failure {
					return -1, row.err
				}
				return unix.InotifyAddWatch(fd, path, mask)
			}
			first, err := state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(calls, qt.Equals, row.failure)
			c.Assert(state.journal, qt.IsNil)
			c.Assert(time.Now().Before(state.setup.retryAfter), qt.Equals, row.delayed)
			c.Assert(fullScans(state), qt.Equals, map[bool]string{true: FullScansWatchLimit}[row.delayed])
			if row.delayed {
				// A second observation and explicit ScanTracked calls have their
				// own watch budget even while this observation is backing off.
				other := &snapshotObservationState{options: state.options}
				t.Cleanup(other.close)
				_, err = other.scan(t.Context(), reuseCheckoutSnapshot)
				c.Assert(err, qt.IsNil)
				c.Assert(other.journal, qt.IsNotNil)
				requireCoveredJournal(t, state.options)
				testSnapshotQuotaFallback(t, state, dir, path, first)
				c.Assert(calls, qt.Equals, row.failure)
				state.setup.retryAfter = time.Now().Add(-time.Second)
			}
			recovered, err := state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(state.journal, qt.IsNotNil)
			c.Assert(fullScans(state), qt.Equals, "")
			c.Assert(calls > row.failure, qt.IsTrue)
			previous := calls
			again, err := state.scan(t.Context(), reusePolledCheckout)
			c.Assert(err, qt.IsNil)
			c.Assert(again.Revision, qt.Equals, recovered.Revision)
			c.Assert(calls, qt.Equals, previous)
		})
	}
}

func fullScans(state *snapshotObservationState) string {
	return (&Observation[Snapshot]{fullScans: &state.fullScans}).FullScans()
}

// A filesystem mounted below the checkout root does not go away between two
// requests, so the reason stays and the next attempt waits.
func TestForeignFilesystemBelowTheRootLeavesNoJournal(t *testing.T) {
	c := qt.New(t)
	proc, err := os.OpenRoot("/proc")
	c.Assert(err, qt.IsNil)
	c.Cleanup(func() { c.Check(proc.Close(), qt.IsNil) })
	version, err := proc.Lstat("version")
	c.Assert(err, qt.IsNil)
	for _, row := range []struct {
		name   string
		path   string
		file   bool
		reason string
	}{
		{"directory", "/proc", false, FullScansFilesystem},
		{"file", "/proc/version", true, FullScansFilesystem},
		{"missing directory", "/proc/goplsd-missing", false, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			if !journalSupported(t, root) {
				t.Skip("the system cannot keep a journal")
			}
			options, err := Pin(testOptions(root))
			c.Assert(err, qt.IsNil)
			setup := &journalSetup{}
			journal := setup.open(options)
			c.Assert(journal, qt.IsNotNil)
			if row.file {
				c.Assert(journal.watchFile(t.Context(), proc, filepath.Base(row.path), row.path, version, version, Fingerprint{}, make([]byte, 512)), qt.IsNil)
			} else {
				journal.watchDirectory(row.path)
			}
			c.Assert(journal.dirty, qt.IsTrue)
			c.Assert(journal.close(), qt.IsNil)
			c.Assert(setup.fullScans(), qt.Equals, row.reason)
			c.Assert(time.Now().Before(setup.retryAfter), qt.Equals, row.reason != "")
		})
	}
}

// Without file marks no journal is kept, and the next attempt waits like
// after an exhausted watch limit.
func TestRefusedFileMarksLeaveNoJournal(t *testing.T) {
	for _, row := range []struct {
		name   string
		err    error
		reason string
	}{
		{"mark limit", unix.ENOSPC, FullScansWatchLimit},
		{"unsupported filesystem", unix.EXDEV, FullScansNoFileEvents},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			if !journalSupported(t, root) {
				t.Skip("the system cannot keep a journal")
			}
			dir := filepath.Join(root, "nested")
			c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
			path := filepath.Join(dir, "source.go")
			write(t, path, "package before\n")
			state := &snapshotObservationState{options: testOptions(root)}
			t.Cleanup(state.close)
			marks := 0
			state.setup.mark = func(int, uint, uint64, int, string) error { marks++; return row.err }
			first, err := state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(marks, qt.Equals, 1)
			c.Assert(state.journal, qt.IsNil)
			c.Assert(fullScans(state), qt.Equals, row.reason)
			testSnapshotQuotaFallback(t, state, dir, path, first)
			c.Assert(marks, qt.Equals, 1)

			state.setup.mark = nil
			state.setup.retryAfter = time.Now().Add(-time.Second)
			_, err = state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(state.journal, qt.IsNotNil)
			c.Assert(fullScans(state), qt.Equals, "")
		})
	}
}

// A container with Docker's default seccomp profile denies fanotify. Two
// observations of one checkout must not fall back to watching every file: the
// reads of one then invalidated the other, and each request installed and
// discarded a whole journal until the watch limit stopped one of them (#602).
func TestDeniedFanotifyInstallsNoWatches(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	if !snapshotJournalFilesystem(root) {
		t.Skip("filesystem is outside Linux journal qualification")
	}
	write(t, filepath.Join(root, "source.go"), "package source\n")
	var states [2]*snapshotObservationState
	for i := range states {
		states[i] = &snapshotObservationState{options: testOptions(root)}
		t.Cleanup(states[i].close)
		states[i].setup.files = func(int, func()) *fanotifyFileJournal { return nil }
		states[i].setup.install = func(int, string, uint32) (int, error) {
			t.Error("a watch was installed for a journal that cannot be kept")
			return -1, unix.EINVAL
		}
	}
	for range 3 {
		for _, state := range states {
			_, err := state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(state.journal, qt.IsNil)
			c.Assert(fullScans(state), qt.Equals, FullScansNoFileEvents)
		}
	}
}

func testSnapshotQuotaFallback(t *testing.T, state *snapshotObservationState, dir, path string, previous Snapshot) {
	t.Helper()
	c := qt.New(t)
	check := func(reuse snapshotReuse) {
		t.Helper()
		actual, err := state.scan(t.Context(), reuse)
		c.Assert(err, qt.IsNil)
		c.Assert(state.journal, qt.IsNil)
		expected, err := Scan(t.Context(), state.options)
		c.Assert(err, qt.IsNil)
		c.Assert(actual.Revision, qt.Equals, expected.Revision)
		c.Assert(actual.Revision, qt.Not(qt.Equals), previous.Revision)
		previous = actual
	}
	write(t, path, "package after\n")
	check(reusePolledCheckout)
	write(t, filepath.Join(dir, "added.go"), "package replacement\n")
	check(reuseCheckoutSnapshot)
	c.Assert(os.Remove(path), qt.IsNil)
	check(reusePolledCheckout)
}
