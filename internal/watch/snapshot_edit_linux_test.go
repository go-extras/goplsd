//go:build linux

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

func newEditState(t testing.TB, options Options) *snapshotObservationState {
	t.Helper()
	state := &snapshotObservationState{options: options}
	t.Cleanup(state.close)
	if _, err := state.scan(t.Context(), reuseCheckoutSnapshot); err != nil {
		t.Fatal(err)
	}
	if state.journal == nil || state.journal.platform.files == nil {
		if os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
			t.Fatal("required fanotify inode marks were unavailable")
		}
		t.Skip("requires a retained fanotify journal")
	}
	return state
}

func TestCheckoutSaveRetainsCoverage(t *testing.T) {
	c := qt.New(t)
	root, _ := fanotifySourceTree(t, 96)
	options := testOptions(root)
	state := newEditState(t, options)
	peer := newEditState(t, options)
	first, second := state.journal, peer.journal
	path := filepath.Join(root, "source_08.go")
	for _, content := range []string{"package source\n// first save\n", "package source\n// next  save\n", "package source\n"} {
		before := state.previous
		old := before.Entries[path]
		write(t, path, content)
		// Unrelated read-only opens still require validation.
		// #nosec G304 -- The test owns this source in a temporary directory.
		_, err := os.ReadFile(filepath.Join(root, "source_12.go"))
		c.Assert(err, qt.IsNil)
		for _, observer := range []*snapshotObservationState{state, peer} {
			after, err := observer.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
			c.Assert(before.Entries[path], qt.Equals, old)
			fresh, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(after.Revision, qt.Equals, fresh.Revision)
			c.Assert(after.Entries, qt.DeepEquals, fresh.Entries)
			c.Assert(after.Bytes, qt.Equals, fresh.Bytes)
			c.Assert(after.HashedBytes, qt.Equals, int64(len(content)))
			c.Assert(after.ReusedBytes, qt.Equals, after.Bytes-after.HashedBytes)
		}
		c.Assert(state.journal, qt.Equals, first)
		c.Assert(peer.journal, qt.Equals, second)
	}
}

func BenchmarkCheckoutSave(b *testing.B) {
	root := b.TempDir()
	options := testOptions(root)
	options.MaxFiles = 5000
	for i := range 4096 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("source_%04d.go", i)), []byte("package sample\n"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	state := newEditState(b, options)
	path := filepath.Join(root, "source_0000.go")
	b.ReportAllocs()
	for b.Loop() {
		if err := os.WriteFile(path, []byte("package sample\n// saved\n"), 0o600); err != nil {
			b.Fatal(err)
		}
		if _, err := state.scan(b.Context(), reuseCheckoutSnapshot); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCheckoutSaveFallsBack(t *testing.T) {
	for name, change := range map[string]func(*testing.T, string, string, *platformSnapshotJournal){
		"second file": func(t *testing.T, _, other string, _ *platformSnapshotJournal) {
			write(t, other, "package second\n")
		},
		"new entry": func(t *testing.T, path, _ string, _ *platformSnapshotJournal) {
			write(t, path+".new", "package added\n")
		},
		"rename over save": func(t *testing.T, path, other string, _ *platformSnapshotJournal) {
			qt.New(t).Assert(os.Rename(other, path), qt.IsNil)
		},
		"attributes": func(t *testing.T, path, _ string, _ *platformSnapshotJournal) {
			qt.New(t).Assert(os.Chmod(path, 0o400), qt.IsNil)
		},
		"lost events": func(t *testing.T, _, _ string, journal *platformSnapshotJournal) {
			group := journal.files.group
			group.mu.Lock()
			group.everyone()
			group.mu.Unlock()
		},
		"unrelated writer": func(t *testing.T, _, other string, _ *platformSnapshotJournal) {
			holdWriter(t, other)
		},
		"writer still open": func(t *testing.T, path, _ string, _ *platformSnapshotJournal) {
			holdWriter(t, path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			root, _ := fanotifySourceTree(t, 3)
			options := testOptions(root)
			state := newEditState(t, options)
			initial := state.journal
			path, other := filepath.Join(root, "source_00.go"), filepath.Join(root, "source_02.go")
			write(t, path, "package saved\n")
			change(t, path, other, initial.platform)
			got, err := state.scan(t.Context(), reuseCheckoutSnapshot)
			c.Assert(err, qt.IsNil)
			c.Assert(state.journal, qt.Not(qt.Equals), initial)
			fresh, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(got.Revision, qt.Equals, fresh.Revision)
		})
	}
}

func holdWriter(t *testing.T, path string) {
	t.Helper()
	c := qt.New(t)
	// #nosec G304 -- The test owns this source in a temporary directory.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Assert(file.Close(), qt.IsNil) })
}

func TestCheckoutSaveHardLinkRequiresWholeWalk(t *testing.T) {
	c := qt.New(t)
	root, _ := fanotifySourceTree(t, 3)
	path := filepath.Join(root, "source_01.go")
	alias := filepath.Join(root, "alias.go")
	c.Assert(os.Link(path, alias), qt.IsNil)
	state := newEditState(t, testOptions(root))
	initial := state.journal
	write(t, path, "package linked\n")
	got, err := state.scan(t.Context(), reuseCheckoutSnapshot)
	c.Assert(err, qt.IsNil)
	c.Assert(state.journal, qt.Not(qt.Equals), initial)
	c.Assert(got.Entries[path].Digest, qt.Equals, got.Entries[alias].Digest)
	c.Assert(got.Entries[path].Digest, qt.Not(qt.Equals), got.Entries[filepath.Join(root, "source_00.go")].Digest)
}

func TestCheckoutSaveChargesUnchangedFiles(t *testing.T) {
	c := qt.New(t)
	root, _ := fanotifySourceTree(t, 2)
	options := testOptions(root)
	options.MaxBytes = 2 * int64(len("package source\n"))
	state := newEditState(t, options)
	write(t, filepath.Join(root, "source_00.go"), "package longer1\n")
	_, err := state.scan(t.Context(), reuseCheckoutSnapshot)
	assertCode(t, err, contract.CodeResourceExhausted)
	c.Assert(state.journal, qt.IsNil)
}

func TestCheckoutSaveDoesNotAdvancePublicJournal(t *testing.T) {
	c := qt.New(t)
	root, _ := fanotifySourceTree(t, 3)
	state := newEditState(t, testOptions(root))
	write(t, filepath.Join(root, "source_00.go"), "package changed\n")
	for range 2 {
		current, err := state.journal.Current(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(current, qt.IsFalse)
	}
}

// Even when a directory event names a single file, an inode event may
// contradict it or the event stream may have lost coverage.
func TestCheckoutSaveRequiresOneProvenWrite(t *testing.T) {
	key := fanotifyFileKey{fsid: [2]int32{7, 9}, handleType: 1, handle: "handle01"}
	other := key
	other.handle = "handle02"
	write := identifiedFanotifyEvent(unix.FAN_OPEN|unix.FAN_MODIFY|unix.FAN_CLOSE_WRITE, key.handle)
	attr := identifiedFanotifyEvent(unix.FAN_ATTRIB, key.handle)
	second := identifiedFanotifyEvent(unix.FAN_MODIFY, other.handle)
	overflow := fanotifyTestEvent(unix.FAN_Q_OVERFLOW, nil)
	for _, tc := range []struct {
		name   string
		events [][]byte
		want   fanotifyFileKey
	}{
		{name: "one write", events: [][]byte{write}, want: key},
		{name: "same inode", events: [][]byte{write, write}, want: key},
		{name: "different inode", events: [][]byte{write, second, write}},
		{name: "attribute change", events: [][]byte{write, attr, write}},
		{name: "overflow before", events: [][]byte{overflow, write}},
		{name: "overflow after", events: [][]byte{write, overflow}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			tracker := &fanotifyFileJournal{opens: map[fanotifyFileKey]int{}}
			group := &fanotifyGroup{
				tracking: map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{key: {tracker: {}}, other: {tracker: {}}},
				members:  map[*fanotifyFileJournal]struct{}{tracker: {}},
			}
			for _, event := range tc.events {
				c.Assert(group.deliver(event), qt.IsNil)
			}
			c.Assert(tracker.changed, qt.IsTrue)
			c.Assert(tracker.written, qt.Equals, tc.want)
		})
	}
}
