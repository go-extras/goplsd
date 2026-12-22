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
			if !snapshotJournalFilesystem(root) {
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
			c.Assert(state.limited.Load(), qt.Equals, row.delayed)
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
			c.Assert(state.limited.Load(), qt.IsFalse)
			c.Assert(calls > row.failure, qt.IsTrue)
			previous := calls
			again, err := state.scan(t.Context(), reusePolledCheckout)
			c.Assert(err, qt.IsNil)
			c.Assert(again.Revision, qt.Equals, recovered.Revision)
			c.Assert(calls, qt.Equals, previous)
		})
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
