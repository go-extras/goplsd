//go:build linux

package watch

import (
	"fmt"
	"os"
	"path/filepath"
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
