//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestFanotifySnapshotJournalDoesNotSpendOneInotifyWatchPerFile(t *testing.T) {
	root := t.TempDir()
	const files = 64
	for index := range files {
		path := filepath.Join(root, fmt.Sprintf("source_%02d.go", index))
		if err := os.WriteFile(path, []byte("package source\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, journal, err := ScanTracked(t.Context(), testOptions(root), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if journal != nil {
		t.Cleanup(func() {
			if err := journal.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	if journal == nil || journal.platform.files == nil {
		if os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
			t.Fatal("required fanotify inode marks were unavailable")
		}
		t.Skip("unprivileged fanotify FID groups are unavailable")
	}
	journal.platform.mu.Lock()
	inotifyWatches := len(journal.platform.watched)
	fanotifyMarks := len(journal.platform.files.proofs)
	journal.platform.mu.Unlock()
	if inotifyWatches != 1 || fanotifyMarks != files {
		t.Fatalf("journal used inotify watches=%d fanotify marks=%d, want 1 and %d", inotifyWatches, fanotifyMarks, files)
	}
}

// Journals for sibling build profiles track mostly the same module cache and
// SDK files. The kernel limits inode marks per user, so each file must cost
// one mark however many journals track it.
func TestFanotifySnapshotJournalsShareOneMarkPerFile(t *testing.T) {
	root, inodes := fanotifySourceTree(t, 16)
	other, _ := fanotifySourceTree(t, 4)
	first := trackFanotify(t, root)
	second := trackFanotify(t, root)
	disjoint := trackFanotify(t, other)
	group := first.platform.files.group
	if second.platform.files.group != group || disjoint.platform.files.group != group {
		t.Fatal("the journals use separate fanotify groups")
	}
	if marks := markedInodes(t, group.fd, inodes); marks != len(inodes) {
		t.Fatalf("two journals hold %d marks on %d files, want one each", marks, len(inodes))
	}

	// Both live journals must see a write to a file they share; a journal
	// over other files must not. Check the fanotify delivery itself, because
	// the directory watches also report the write.
	if err := os.WriteFile(filepath.Join(root, "source_03.go"), []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	group.mu.Lock()
	err := group.pump(t.Context())
	delivered := [3]bool{first.platform.files.changed, second.platform.files.changed, disjoint.platform.files.changed}
	group.mu.Unlock()
	if err != nil || delivered != [3]bool{true, true, false} {
		t.Fatalf("the write marked first, second, disjoint changed = %v (err %v), want true, true, false", delivered, err)
	}
	for name, journal := range map[string]*SnapshotJournal{"first": first, "second": second} {
		if current, err := journal.Current(t.Context()); err != nil || current {
			t.Fatalf("the %s journal is current=%v err=%v after a write", name, current, err)
		}
	}
	if current, err := disjoint.Current(t.Context()); err != nil || !current {
		t.Fatalf("the disjoint journal is current=%v err=%v after a write elsewhere", current, err)
	}
}

// Closing a journal must remove only the marks no other journal needs, without
// queueing events for the journals that remain, and the last journal must
// release the group with every mark.
func TestFanotifySnapshotJournalCloseKeepsSharedMarksQuiet(t *testing.T) {
	root, inodes := fanotifySourceTree(t, 16)
	other, _ := fanotifySourceTree(t, 4)
	first := trackFanotify(t, root)
	second := trackFanotify(t, root)
	keep := trackFanotify(t, other)
	// The group reads its own queue in the background, so watch the files
	// through a separate group to see whether removing marks opened them.
	observer := observeFanotify(t, root)
	group := first.platform.files.group
	if second.platform.files.group != group || keep.platform.files.group != group {
		t.Fatal("the journals use separate fanotify groups")
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if marks := markedInodes(t, group.fd, inodes); marks != len(inodes) {
		t.Fatalf("the remaining journal holds %d marks on %d files", marks, len(inodes))
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if marks := markedInodes(t, group.fd, inodes); marks != 0 {
		t.Fatalf("%d marks remain on files no journal tracks", marks)
	}
	var buffer [4096]byte
	queued, err := unix.Read(observer, buffer[:])
	if queued > 0 || !errors.Is(err, unix.EAGAIN) {
		t.Fatalf("closing journals queued %d bytes of events (err %v)", queued, err)
	}
	if current, err := keep.Current(t.Context()); err != nil || !current {
		t.Fatalf("the remaining journal is current=%v err=%v", current, err)
	}

	if err := keep.Close(); err != nil {
		t.Fatal(err)
	}
	sharedFanotify.mu.Lock()
	shared := sharedFanotify.group
	sharedFanotify.mu.Unlock()
	if shared == group {
		t.Fatal("the group stayed open after its last journal closed")
	}
	if _, err := unix.FcntlInt(uintptr(group.fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("the group descriptor is still open: %v", err)
	}
}

// Removing a mark leaves its queued events in the queue. A journal that marks
// the same file again must not receive them: its scan already saw the write
// they report, so treating it as a change would only rescan the scope.
func TestFanotifyMarkedAgainFileMissesEventsOfItsPreviousMark(t *testing.T) {
	root, _ := fanotifySourceTree(t, 4)
	other, _ := fanotifySourceTree(t, 4)
	keep := trackFanotify(t, other)
	first := trackFanotify(t, root)
	group := first.platform.files.group
	if keep.platform.files.group != group {
		t.Fatal("the journals use separate fanotify groups")
	}
	// Stop the background reader, so that events stay queued until a pump
	// reads them. An open wakes it, and it stops before reading again.
	group.stop()
	if file, err := os.Open(filepath.Join(other, "source_00.go")); err != nil { // #nosec G304 -- The file is in the test's own temporary directory.
		t.Fatal(err)
	} else if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-group.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader did not stop")
	}
	path := filepath.Join(root, "source_01.go")
	if err := os.WriteFile(path, []byte("package source\n\n// changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := trackFanotify(t, root)
	if second.platform.files.group != group {
		t.Fatal("the new journal uses another group")
	}
	if current, err := second.Current(t.Context()); err != nil || !current {
		t.Fatalf("the journal that marked the files again is current=%v err=%v", current, err)
	}
}

// A mark that could not be removed keeps queueing events of its file for no
// journal. A journal that later tracks the moved file must not receive the
// events queued before it did.
func TestFanotifyMovedFileTrackedAgainMissesEventsOfItsStrandedMark(t *testing.T) {
	root, _ := fanotifySourceTree(t, 4)
	other, _ := fanotifySourceTree(t, 4)
	keep := trackFanotify(t, other)
	first := trackFanotify(t, root)
	group := first.platform.files.group
	if keep.platform.files.group != group {
		t.Fatal("the journals use separate fanotify groups")
	}
	destination := t.TempDir()
	moved := filepath.Join(destination, "moved.go")
	if err := os.Rename(filepath.Join(root, "source_03.go"), moved); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	group.stop()
	if file, err := os.Open(filepath.Join(other, "source_00.go")); err != nil { // #nosec G304 -- The file is in the test's own temporary directory.
		t.Fatal(err)
	} else if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-group.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader did not stop")
	}
	// The stranded mark queues this write for no journal.
	if err := os.WriteFile(moved, []byte("package source\n\n// moved and changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	second := trackFanotify(t, destination)
	if second.platform.files.group != group {
		t.Fatal("the new journal uses another group")
	}
	if current, err := second.Current(t.Context()); err != nil || !current {
		t.Fatalf("the journal that tracks the moved file is current=%v err=%v", current, err)
	}
	group.mu.Lock()
	stranded := len(group.stranded)
	group.mu.Unlock()
	if stranded != 0 {
		t.Fatalf("a tracked file still counts as stranded (%d)", stranded)
	}
}

// A single long-lived journal must not pin every retired group's marks.
// Keep all survivors alive until a replacement is already watching files.
func TestFanotifyGroupWithStrandedMarksStopsBeingShared(t *testing.T) {
	other, _ := fanotifySourceTree(t, 4)
	limit := fanotifyStrandedLimit
	fanotifyStrandedLimit = 1
	t.Cleanup(func() { fanotifyStrandedLimit = limit })
	var survivors []*SnapshotJournal
	for round := range 3 {
		root, _ := fanotifySourceTree(t, 4)
		keep := trackFanotify(t, other)
		first := trackFanotify(t, root)
		group := first.platform.files.group
		if keep.platform.files.group != group {
			t.Fatal("the journals use separate fanotify groups")
		}
		survivors = append(survivors, keep)
		moved := filepath.Join(t.TempDir(), "moved.go")
		if err := os.Rename(filepath.Join(root, "source_02.go"), moved); err != nil {
			t.Fatal(err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-group.done:
		default:
			t.Fatalf("round %d: the retired reader still runs with a live peer", round)
		}
		if _, err := unix.FcntlInt(uintptr(group.fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
			t.Fatalf("round %d: retired group descriptor still open: %v", round, err)
		}
	}

	next := trackFanotify(t, other)
	for _, keep := range survivors {
		files := keep.platform.files
		if next.platform.files.group == files.group {
			t.Fatal("a group with stranded marks took a new journal")
		}
		// Even a second drain must not read an fd that the new group
		// might already own. The old journal remains invalid until closed.
		for range 2 {
			if _, changed, err := files.drain(t.Context(), nil); err != nil || !changed {
				t.Fatalf("retired group returned changed=%v err=%v", changed, err)
			}
		}
		if current, err := keep.Current(t.Context()); err != nil || current {
			t.Fatalf("retired journal returned current=%v err=%v", current, err)
		}
		if err := keep.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if current, err := next.Current(t.Context()); err != nil || !current {
		t.Fatalf("closing retired journals affected their successor: current=%v err=%v", current, err)
	}
	if err := os.WriteFile(filepath.Join(other, "source_00.go"), []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current, err := next.Current(t.Context()); err != nil || current {
		t.Fatalf("successor missed a write: current=%v err=%v", current, err)
	}
}

// A journal verifies an opened file by opening it again under a read lease.
// The verified content also settles the open for every other journal that
// tracks the file, and the verification causes no other one.
func TestFanotifyOverlappingJournalsSettleVerificationOpens(t *testing.T) {
	root, _ := fanotifySourceTree(t, 16)
	first := trackFanotify(t, root)
	second := trackFanotify(t, root)
	pending := func() (int, int) {
		t.Helper()
		group := first.platform.files.group
		group.mu.Lock()
		defer group.mu.Unlock()
		if err := group.pump(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(first.platform.files.opens), len(second.platform.files.opens)
	}
	if a, b := pending(); a != 0 || b != 0 {
		t.Fatalf("idle journals have %d and %d pending opens after their scans", a, b)
	}
	readElsewhere(t, filepath.Join(root, "source_05.go"))
	if a, b := pending(); a != 1 || b != 1 {
		t.Fatalf("one read reached the journals as %d and %d opens", a, b)
	}
	for round := range 4 {
		for name, journal := range map[string]*SnapshotJournal{"first": first, "second": second} {
			if current, err := journal.Current(t.Context()); err != nil || !current {
				t.Fatalf("round %d: the %s journal is current=%v err=%v", round, name, current, err)
			}
			if a, b := pending(); a != 0 || b != 0 {
				t.Fatalf("round %d: after the %s journal checked, %d and %d opens are pending", round, name, a, b)
			}
		}
	}

	if err := os.WriteFile(filepath.Join(root, "source_05.go"), []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, journal := range map[string]*SnapshotJournal{"first": first, "second": second} {
		if current, err := journal.Current(t.Context()); err != nil || current {
			t.Fatalf("the %s journal is current=%v err=%v after a write", name, current, err)
		}
	}
}

// The first scan of a tree reads and watches each file with one open, also when
// several scanners share the work. The later checks need no walk.
func TestFirstTrackedScanWatchesEveryFileItReads(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	files := 0
	for directory := range 24 {
		c.Assert(os.MkdirAll(filepath.Join(root, fmt.Sprintf("d%02d/below", directory)), 0o700), qt.IsNil)
		for file := range 8 {
			write(t, filepath.Join(root, fmt.Sprintf("d%02d/below/f%d.go", directory, file)), fmt.Sprintf("package d%d\n\nconst F%d = 1\n", directory, file))
			files++
		}
		write(t, filepath.Join(root, fmt.Sprintf("d%02d/empty.txt", directory)), "")
		files++
	}
	options := testOptions(root)
	options.MaxFiles = 1000
	want, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	snapshot, journal := requireCoveredJournal(t, options)
	c.Assert(snapshot.Revision, qt.Equals, want.Revision)
	c.Assert(snapshot.Entries, qt.DeepEquals, want.Entries)
	c.Assert(snapshot.HashedBytes, qt.Equals, want.HashedBytes)
	c.Assert(journal.platform.files.proofs, qt.HasLen, files)
	for _, proof := range journal.platform.files.proofs {
		c.Assert(proof.fingerprint, qt.Equals, want.Entries[proof.path])
	}
	for _, change := range []string{"d07/below/f3.go", "d23/empty.txt"} {
		current, err := journal.Current(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(current, qt.IsTrue)
		write(t, filepath.Join(root, change), "package changed\n")
		current, err = journal.Current(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(current, qt.IsFalse)
		c.Assert(journal.Close(), qt.IsNil)
		_, journal = requireCoveredJournal(t, options)
	}
}

// goplsd opens the files of a project only to read them. These opens need no
// check, but a write of this process is a change as any other.
func TestFanotifyLeavesOutTheOpensOfThisProcess(t *testing.T) {
	c := qt.New(t)
	root, _ := fanotifySourceTree(t, 4)
	journal := trackFanotify(t, root)
	path := filepath.Join(root, "source_02.go")
	pump := func() (opens int, changed bool) {
		files := journal.platform.files
		files.group.mu.Lock()
		defer files.group.mu.Unlock()
		c.Assert(files.group.pump(t.Context()), qt.IsNil)
		return len(files.opens), files.changed
	}
	// #nosec G304 -- The file is in the test's own temporary directory.
	_, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	opens, changed := pump()
	c.Assert(opens, qt.Equals, 0)
	c.Assert(changed, qt.IsFalse)
	readElsewhere(t, path)
	opens, changed = pump()
	c.Assert(opens, qt.Equals, 1)
	c.Assert(changed, qt.IsFalse)
	current, err := journal.Current(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)
	_, changed = pump()
	c.Assert(changed, qt.IsTrue)
}

// Each caller owns its platform journal lock for the entire check.
// Exercise the separate group-level handoff without relying on the kernel
// delivering distinct events for two opens of the same inode.
func TestFanotifyRevalidationWaitsOnlyForOverlappingProofs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		g := &fanotifyGroup{members: make(map[*fanotifyFileJournal]struct{})}
		journal := func(handles ...string) *fanotifyFileJournal {
			j := &fanotifyFileJournal{group: g, proofs: make(map[fanotifyFileKey]snapshotFileProof)}
			for _, handle := range handles {
				j.proofs[fanotifyFileKey{handle: handle}] = snapshotFileProof{}
			}
			g.members[j] = struct{}{}
			return j
		}
		first := journal("one", "shared")
		second := journal("two", "shared", "three")
		disjoint := journal("other")
		c.Assert(first.beginRevalidation(t.Context()), qt.IsTrue)
		c.Assert(disjoint.beginRevalidation(t.Context()), qt.IsTrue)
		start := func(ctx context.Context) <-chan bool {
			started := make(chan bool, 1)
			go func() { started <- second.beginRevalidation(ctx) }()
			synctest.Wait()
			select {
			case result := <-started:
				t.Fatalf("overlapping journal returned %v while the first verifier was active", result)
			default:
			}
			return started
		}
		ctx, cancel := context.WithCancel(t.Context())
		canceled := start(ctx)
		cancel()
		c.Assert(<-canceled, qt.IsFalse)
		c.Assert(second.revalidating, qt.IsNil)
		waiting := start(t.Context())
		first.endRevalidation()
		c.Assert(<-waiting, qt.IsTrue)
		second.endRevalidation()
		disjoint.endRevalidation()
	})
}

// The first verifier can prove the second journal's pending open while
// that journal waits. A later open or change still needs its own check.
func TestFanotifyWaiterUsesOnlySettledProofs(t *testing.T) {
	root, _ := fanotifySourceTree(t, 1)
	path := filepath.Join(root, "source_00.go")
	info, err := os.Stat(path)
	qt.New(t).Assert(err, qt.IsNil)
	key := fanotifyFileKey{handle: "shared"}
	proof := snapshotFileProof{path: path, info: info, fingerprint: Fingerprint{Size: info.Size()}}
	for _, tc := range []struct {
		name    string
		current bool
	}{
		{name: "settled", current: true},
		{name: "reopened"},
		{name: "changed"},
		{name: "queued change"},
		{name: "retired"},
		{name: "different digest"},
		{name: "directory changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				// A nonblocking pipe supplies the directory event stream.
				// The proof has no digest, so any attempt to verify the file
				// again must fall back to a scan.
				var pipe [2]int
				c.Assert(unix.Pipe2(pipe[:], unix.O_CLOEXEC|unix.O_NONBLOCK), qt.IsNil)
				defer func() { c.Assert(unix.Close(pipe[0]), qt.IsNil) }()
				defer func() { c.Assert(unix.Close(pipe[1]), qt.IsNil) }()
				g := &fanotifyGroup{source: func([]byte) (int, error) { return -1, unix.EAGAIN }}
				first := &fanotifyFileJournal{group: g, proofs: map[fanotifyFileKey]snapshotFileProof{key: proof}}
				second := &fanotifyFileJournal{group: g, proofs: first.proofs, opens: map[fanotifyFileKey]int{key: 1}}
				g.members = map[*fanotifyFileJournal]struct{}{first: {}, second: {}}
				g.tracking = map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{key: g.members}
				journal := platformSnapshotJournal{fd: pipe[0], mountFD: pipe[0], files: second}
				c.Assert(first.beginRevalidation(t.Context()), qt.IsTrue)
				type outcome struct {
					current bool
					err     error
				}
				result := make(chan outcome, 1)
				go func() {
					current, checkErr := journal.current(t.Context())
					result <- outcome{current, checkErr}
				}()
				synctest.Wait()
				c.Assert(result, qt.HasLen, 0)
				verified := proof
				if tc.name == "different digest" {
					verified.fingerprint.Digest[0]++
				}
				g.mu.Lock()
				g.settle(first, key, verified)
				switch tc.name {
				case "reopened":
					second.opens[key]++
				case "changed":
					second.changed = true
				case "queued change":
					g.source = func([]byte) (int, error) {
						second.changed = true
						return -1, unix.EAGAIN
					}
				case "retired":
					g.retired = true
				}
				g.mu.Unlock()
				if tc.name == "directory changed" {
					var event [unix.SizeofInotifyEvent]byte
					binary.NativeEndian.PutUint32(event[4:], unix.IN_CREATE)
					_, err := unix.Write(pipe[1], event[:])
					c.Assert(err, qt.IsNil)
				}
				first.endRevalidation()
				got := <-result
				c.Assert(got.err, qt.IsNil)
				c.Assert(got.current, qt.Equals, tc.current)
				c.Assert(second.revalidating, qt.IsNil)
			})
		})
	}
}

// settle may discard another journal's open only when the verified content
// proves that journal's record of the same file. It never discards the
// verifier's own opens, the opens of a journal that is revalidating, or the
// opens of other files.
func TestFanotifySettleKeepsOpensItCannotProve(t *testing.T) {
	root, _ := fanotifySourceTree(t, 2)
	info, err := os.Stat(filepath.Join(root, "source_00.go"))
	if err != nil {
		t.Fatal(err)
	}
	otherInfo, err := os.Stat(filepath.Join(root, "source_01.go"))
	if err != nil {
		t.Fatal(err)
	}
	key := fanotifyFileKey{handle: "verified"}
	otherKey := fanotifyFileKey{handle: "other"}
	verified := snapshotFileProof{path: "a", info: info, fingerprint: Fingerprint{Digest: [32]byte{1}, Size: 15}}
	for _, tc := range []struct {
		name         string
		change       func(*snapshotFileProof)
		revalidating bool
		settled      bool
	}{
		{name: "same content", settled: true},
		{name: "other path to the same content", change: func(p *snapshotFileProof) { p.path = "b" }, settled: true},
		{name: "revalidating member", revalidating: true},
		{name: "different digest", change: func(p *snapshotFileProof) { p.fingerprint.Digest = [32]byte{2} }},
		{name: "different size", change: func(p *snapshotFileProof) { p.fingerprint.Size++ }},
		{name: "different header bytes", change: func(p *snapshotFileProof) { p.fingerprint.HeaderBytes = 8 }},
		{name: "different file", change: func(p *snapshotFileProof) { p.info = otherInfo }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			recorded := verified
			if tc.change != nil {
				tc.change(&recorded)
			}
			verifier := &fanotifyFileJournal{
				proofs: map[fanotifyFileKey]snapshotFileProof{key: verified},
				opens:  map[fanotifyFileKey]int{key: 1},
			}
			member := &fanotifyFileJournal{
				proofs: map[fanotifyFileKey]snapshotFileProof{key: recorded, otherKey: verified},
				opens:  map[fanotifyFileKey]int{key: 2, otherKey: 1},
			}
			if tc.revalidating {
				member.revalidating = make(chan struct{})
			}
			group := &fanotifyGroup{tracking: map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{
				key:      {verifier: {}, member: {}},
				otherKey: {member: {}},
			}}
			group.settle(verifier, key, verified)
			want := map[fanotifyFileKey]int{key: 2, otherKey: 1}
			if tc.settled {
				want = map[fanotifyFileKey]int{otherKey: 1}
			}
			c.Assert(member.opens, qt.DeepEquals, want)
			c.Assert(verifier.opens, qt.DeepEquals, map[fanotifyFileKey]int{key: 1})
		})
	}
}

// The kernel replaces the events that do not fit in a group's queue with one
// overflow event, which makes every journal of the process stale. Sibling
// journals share the group and its queue, so a group read only when some
// journal drained overflowed whenever a package load opened more tracked files
// than the queue holds, and every external scope rescanned. The group must
// empty its queue as it fills, and lose no open.
func TestFanotifyGroupReadsItsQueueBetweenDrains(t *testing.T) {
	data, err := os.ReadFile("/proc/sys/fs/fanotify/max_queued_events")
	if err != nil {
		t.Skipf("the fanotify queue limit is unreadable: %v", err)
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || limit <= 0 || limit > 1<<16 {
		t.Skipf("the fanotify queue holds %q events", strings.TrimSpace(string(data)))
	}
	files := limit + 1024
	root, _ := fanotifySourceTree(t, files)
	options := testOptions(root)
	options.MaxFiles = files + 16 // The directories count as entries.
	options.MaxBytes = 1 << 30
	journal := trackFanotifyWith(t, options)
	tracked := journal.platform.files
	if _, _, err := tracked.drain(t.Context(), nil); err != nil {
		t.Fatal(err)
	}

	paths, err := filepath.Glob(filepath.Join(root, "source_*.go"))
	if err != nil || len(paths) != files {
		t.Fatalf("found %d of %d files (err %v)", len(paths), files, err)
	}
	// Every chunk fits the queue with room to spare, so only a group that
	// reads it between drains can take the next one without overflowing.
	chunk := min(4096, max(limit/2, 1))
	for start := 0; start < len(paths); start += chunk {
		readElsewhere(t, paths[start:min(start+chunk, len(paths))]...)
		awaitEmptyFanotifyQueue(t, tracked.group.fd)
	}
	opens, changed, err := tracked.drain(t.Context(), nil)
	if err != nil || changed {
		t.Fatalf("the drain after %d opens reports changed=%v err=%v", files, changed, err)
	}
	if len(opens) != files {
		t.Fatalf("the drain reports opens of %d files, want %d", len(opens), files)
	}
	for key, count := range opens {
		if count != 1 {
			t.Fatalf("the drain reports %d opens of %v, want 1", count, key)
		}
	}

	// With the reader held off, the same opens overflow the queue. The kernel
	// must report that as an overflow event, distinct from malformed input,
	// and the overflow must still make the journal stale.
	group := tracked.group
	group.mu.Lock()
	for _, path := range paths {
		file, err := os.Open(path) // #nosec G304 -- The file is in the test's own temporary directory.
		if err != nil {
			group.mu.Unlock()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			group.mu.Unlock()
			t.Fatal(err)
		}
	}
	overflows, delivered := 0, error(nil)
	for {
		count, err := unix.Read(group.fd, group.buffer[:])
		if count <= 0 {
			if !errors.Is(err, unix.EAGAIN) {
				delivered = err
			}
			break
		}
		for offset := 0; offset+unix.FAN_EVENT_METADATA_LEN <= count; {
			if binary.NativeEndian.Uint64(group.buffer[offset+8:offset+16])&unix.FAN_Q_OVERFLOW != 0 {
				overflows++
			}
			offset += int(binary.NativeEndian.Uint32(group.buffer[offset : offset+4]))
		}
		if err := group.deliver(group.buffer[:count]); err != nil {
			delivered = err
			break
		}
	}
	changed = tracked.changed
	group.mu.Unlock()
	if overflows != 1 || delivered != nil || !changed {
		t.Fatalf("%d opens left unread queued %d overflow events (err %v) and changed=%v, want one overflow and a change",
			files, overflows, delivered, changed)
	}
}

// Every event that might stand for a change the group cannot attribute to the
// files it marks reaches every journal: an overflow, an event without a file
// identifier, and malformed metadata, which also ends the read. An open of a
// tracked file reaches only the journals that track it.
func TestFanotifyDeliverReachesEveryJournalWhenItCannotAttributeAnEvent(t *testing.T) {
	key := fanotifyFileKey{fsid: [2]int32{7, 9}, handleType: 1, handle: "handle01"}
	for _, tc := range []struct {
		name      string
		data      []byte
		err       bool
		everyone  bool
		trackerOp int
	}{
		{name: "open of a tracked file", data: identifiedFanotifyEvent(unix.FAN_OPEN, key.handle), trackerOp: 1},
		{name: "write to a tracked file", data: identifiedFanotifyEvent(unix.FAN_MODIFY, key.handle), trackerOp: -1},
		{name: "open of an untracked file", data: identifiedFanotifyEvent(unix.FAN_OPEN, "handle02")},
		{name: "overflow", data: fanotifyTestEvent(unix.FAN_Q_OVERFLOW, nil), everyone: true},
		{name: "event without a file identifier", data: fanotifyTestEvent(unix.FAN_OPEN, nil), everyone: true},
		{name: "short metadata", data: fanotifyTestEvent(unix.FAN_OPEN, nil)[:10], err: true, everyone: true},
		{name: "unknown metadata version", data: func() []byte {
			event := identifiedFanotifyEvent(unix.FAN_OPEN, key.handle)
			event[4]++
			return event
		}(), err: true, everyone: true},
		{name: "event longer than the read", data: identifiedFanotifyEvent(unix.FAN_OPEN, key.handle)[:30], err: true, everyone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			tracker := &fanotifyFileJournal{opens: map[fanotifyFileKey]int{}}
			bystander := &fanotifyFileJournal{opens: map[fanotifyFileKey]int{}}
			group := &fanotifyGroup{
				tracking: map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{key: {tracker: {}}},
				members:  map[*fanotifyFileJournal]struct{}{tracker: {}, bystander: {}},
			}
			err := group.deliver(tc.data)
			c.Assert(err != nil, qt.Equals, tc.err, qt.Commentf("err %v", err))
			c.Assert(bystander.changed, qt.Equals, tc.everyone)
			c.Assert(bystander.opens, qt.HasLen, 0)
			c.Assert(tracker.changed, qt.Equals, tc.everyone || tc.trackerOp < 0)
			wantOpens := map[fanotifyFileKey]int{}
			if tc.trackerOp > 0 {
				wantOpens[key] = 1
			}
			c.Assert(tracker.opens, qt.DeepEquals, wantOpens)
		})
	}
}

// A synchronous pump holds the group mutex, which every other journal needs
// for its own drain and close. When the queue keeps filling, the pump must
// stop at its bound and leave its journal unproven instead of reading on.
func TestFanotifyDrainStopsAtItsBoundWhileEventsKeepArriving(t *testing.T) {
	c := qt.New(t)
	info := binary.NativeEndian.AppendUint16([]byte{unix.FAN_EVENT_INFO_TYPE_FID, 0}, 28)
	info = binary.NativeEndian.AppendUint32(info, 7)
	info = binary.NativeEndian.AppendUint32(info, 9)
	info = binary.NativeEndian.AppendUint32(info, 8)
	info = binary.NativeEndian.AppendUint32(info, 1)
	untracked := fanotifyTestEvent(unix.FAN_OPEN, append(info, "handle02"...))
	reads := 0
	journal := &fanotifyFileJournal{opens: map[fanotifyFileKey]int{}}
	group := &fanotifyGroup{
		source: func(buffer []byte) (int, error) {
			reads++
			return copy(buffer, untracked), nil
		},
		tracking: map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{},
		members:  map[*fanotifyFileJournal]struct{}{journal: {}},
	}
	journal.group = group
	opens, changed, err := journal.drain(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(changed, qt.IsTrue)
	c.Assert(opens, qt.HasLen, 0)
	c.Assert(reads, qt.Equals, fanotifyPumpBuffers)

	// A queue that empties within the bound proves freshness as before.
	reads = 0
	group.source = func(buffer []byte) (int, error) {
		reads++
		if reads > 3 {
			return -1, unix.EAGAIN
		}
		return copy(buffer, untracked), nil
	}
	_, changed, err = journal.drain(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	c.Assert(changed, qt.IsFalse)
	c.Assert(reads, qt.Equals, 4)
}

// The reader takes the group mutex for one buffer at a time. If it kept the
// mutex until the queue emptied, a queue that keeps filling would hold off the
// last close, which needs the mutex before it can stop the reader, forever.
func TestFanotifyLastCloseEndsWhileEventsKeepArriving(t *testing.T) {
	// A pipe with unread data stays readable, and the source never reports
	// an empty queue, so the reader never waits.
	readable, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := writer.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	raw, err := readable.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	overflow := fanotifyTestEvent(unix.FAN_Q_OVERFLOW, nil)
	var reads atomic.Int64
	var exhausted atomic.Bool
	journal := &fanotifyFileJournal{opens: map[fanotifyFileKey]int{}}
	reading, stop := context.WithCancel(context.Background())
	group := &fanotifyGroup{file: readable, stop: stop, done: make(chan struct{}),
		source: func(buffer []byte) (int, error) {
			if exhausted.Load() {
				return -1, unix.EAGAIN
			}
			reads.Add(1)
			return copy(buffer, overflow), nil
		},
		tracking: map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}{},
		members:  map[*fanotifyFileJournal]struct{}{journal: {}},
	}
	journal.group = group
	go group.read(reading, raw)
	closed := make(chan error, 1)
	finished := make(chan struct{})
	var closing atomic.Bool
	t.Cleanup(func() {
		// After a failure, let the reader find the queue empty, so that a
		// close stuck behind it releases sharedFanotify for later tests.
		exhausted.Store(true)
		if closing.Load() {
			<-finished
			return
		}
		stop()
		if err := readable.Close(); err != nil {
			t.Error(err)
		}
		<-group.done
	})
	deadline := time.Now().Add(10 * time.Second)
	for reads.Load() < 100 {
		if time.Now().After(deadline) {
			t.Fatal("the reader did not read")
		}
		time.Sleep(time.Millisecond)
	}

	closing.Store(true)
	go func() {
		defer close(finished)
		closed <- journal.close()
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the last close waited behind a queue that kept filling")
	}
	select {
	case <-group.done:
	default:
		t.Fatal("the last close returned before the reader")
	}
}

// identifiedFanotifyEvent encodes a file event with an eight-byte handle.
func identifiedFanotifyEvent(mask uint64, handle string) []byte {
	info := binary.NativeEndian.AppendUint16([]byte{unix.FAN_EVENT_INFO_TYPE_FID, 0}, 28)
	info = binary.NativeEndian.AppendUint32(info, 7)
	info = binary.NativeEndian.AppendUint32(info, 9)
	info = binary.NativeEndian.AppendUint32(info, 8)
	info = binary.NativeEndian.AppendUint32(info, 1)
	return fanotifyTestEvent(mask, append(info, handle...))
}

// fanotifyTestEvent encodes one event without a descriptor, followed by info.
func fanotifyTestEvent(mask uint64, info []byte) []byte {
	// #nosec G115 -- A test event is a few dozen bytes long.
	event := binary.NativeEndian.AppendUint32(nil, uint32(unix.FAN_EVENT_METADATA_LEN+len(info)))
	event = append(event, unix.FANOTIFY_METADATA_VERSION, 0)
	event = binary.NativeEndian.AppendUint16(event, unix.FAN_EVENT_METADATA_LEN)
	event = binary.NativeEndian.AppendUint64(event, mask)
	event = binary.NativeEndian.AppendUint32(event, uint32(0xffffffff)) // FAN_NOFD
	event = binary.NativeEndian.AppendUint32(event, 1)
	return append(event, info...)
}

func awaitEmptyFanotifyQueue(t *testing.T, fd int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		// #nosec G115 -- A Linux file descriptor fits in the poll ABI's int32.
		ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
		if err != nil && !errors.Is(err, unix.EINTR) {
			t.Fatal(err)
		}
		if ready == 0 && err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing read the fanotify queue between drains")
		}
		time.Sleep(time.Millisecond)
	}
}

// observeFanotify watches the files in root through a group of its own and
// returns its nonblocking descriptor.
func observeFanotify(t *testing.T, root string) int {
	t.Helper()
	fd, err := unix.FanotifyInit(unix.FAN_CLASS_NOTIF|unix.FAN_REPORT_FID|unix.FAN_CLOEXEC|unix.FAN_NONBLOCK,
		unix.O_RDONLY|unix.O_LARGEFILE|unix.O_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Close(fd); err != nil {
			t.Error(err)
		}
	})
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if err := unix.FanotifyMark(fd, unix.FAN_MARK_ADD, snapshotFanotifyMask, unix.AT_FDCWD,
			filepath.Join(root, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	return fd
}

func fanotifySourceTree(t *testing.T, files int) (string, map[uint64]bool) {
	t.Helper()
	root := t.TempDir()
	inodes := make(map[uint64]bool, files)
	for index := range files {
		path := filepath.Join(root, fmt.Sprintf("source_%02d.go", index))
		if err := os.WriteFile(path, []byte("package source\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("no inode number")
		}
		inodes[stat.Ino] = true
	}
	return root, inodes
}

func trackFanotify(t *testing.T, root string) *SnapshotJournal {
	t.Helper()
	return trackFanotifyWith(t, testOptions(root))
}

func trackFanotifyWith(t *testing.T, options Options) *SnapshotJournal {
	t.Helper()
	_, journal, err := ScanTracked(t.Context(), options, Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if journal != nil {
		t.Cleanup(func() {
			if err := journal.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	if journal == nil || journal.platform.files == nil {
		if os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
			t.Fatal("required fanotify inode marks were unavailable")
		}
		t.Skip("unprivileged fanotify FID groups are unavailable")
	}
	return journal
}

// markedInodes counts the group's kernel marks on the given inodes.
func markedInodes(t *testing.T, fd int, inodes map[uint64]bool) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
	if err != nil {
		t.Fatal(err)
	}
	marks := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		field, found := strings.CutPrefix(line, "fanotify ino:")
		if !found {
			continue
		}
		hex, _, _ := strings.Cut(field, " ")
		inode, err := strconv.ParseUint(hex, 16, 64)
		if err != nil {
			t.Fatalf("unreadable fdinfo line %q", line)
		}
		if inodes[inode] {
			marks++
		}
	}
	return marks
}
