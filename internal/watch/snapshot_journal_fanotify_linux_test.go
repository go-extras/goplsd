//go:build linux

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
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
// one mark however many journals track it, and the mark must go when the last
// of them closes.
func TestFanotifySnapshotJournalsShareOneMarkPerFile(t *testing.T) {
	root := t.TempDir()
	const files = 16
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
	track := func() *SnapshotJournal {
		t.Helper()
		_, journal, err := ScanTracked(t.Context(), testOptions(root), Snapshot{})
		if err != nil {
			t.Fatal(err)
		}
		if journal == nil || journal.platform.files == nil {
			if journal != nil {
				if err := journal.Close(); err != nil {
					t.Error(err)
				}
			}
			if os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
				t.Fatal("required fanotify inode marks were unavailable")
			}
			t.Skip("unprivileged fanotify FID groups are unavailable")
		}
		t.Cleanup(func() {
			if err := journal.Close(); err != nil {
				t.Error(err)
			}
		})
		return journal
	}
	first := track()
	second := track()
	group := first.platform.files.group
	if second.platform.files.group != group {
		t.Fatal("the journals use separate fanotify groups")
	}
	if marks := markedInodes(t, group.fd, inodes); marks != files {
		t.Fatalf("two journals hold %d marks on %d files, want one each", marks, files)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if marks := markedInodes(t, group.fd, inodes); marks != files {
		t.Fatalf("the remaining journal holds %d marks on %d files", marks, files)
	}
	if current, err := second.Current(t.Context()); err != nil || !current {
		t.Fatalf("the remaining journal is current=%v err=%v before any change", current, err)
	}
	if err := os.WriteFile(filepath.Join(root, "source_03.go"), []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current, err := second.Current(t.Context()); err != nil || current {
		t.Fatalf("the remaining journal is current=%v err=%v after a write", current, err)
	}

	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	sharedFanotify.mu.Lock()
	open := sharedFanotify.group == group
	sharedFanotify.mu.Unlock()
	if open {
		if marks := markedInodes(t, group.fd, inodes); marks != 0 {
			t.Fatalf("%d marks remain after both journals closed", marks)
		}
	}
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
