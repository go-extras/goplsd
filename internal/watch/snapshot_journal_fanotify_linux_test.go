//go:build linux

package watch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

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
	// over other files must not.
	if err := os.WriteFile(filepath.Join(root, "source_03.go"), []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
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
	group.mu.Lock()
	var buffer [4096]byte
	queued, err := unix.Read(group.fd, buffer[:])
	group.mu.Unlock()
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

// A journal verifies an opened file by opening it again under a read lease.
// That open reaches every journal tracking the file. Unless the verified
// content settles it for them, overlapping journals revalidate each other's
// verification opens on every check, forever.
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
	// #nosec G304 -- The file is in the test's own temporary directory.
	if _, err := os.ReadFile(filepath.Join(root, "source_05.go")); err != nil {
		t.Fatal(err)
	}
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
