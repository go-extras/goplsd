//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func trackedSnapshotFile(t *testing.T) (string, Snapshot, *SnapshotJournal) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	if err := os.WriteFile(path, []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, journal, err := ScanTracked(t.Context(), testOptions(root), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if journal == nil {
		if snapshotJournalFilesystem(root) {
			t.Fatal("snapshot journal setup failed on a claimed supported filesystem")
		}
		t.Skip("filesystem does not support the snapshot journal")
	}
	t.Cleanup(func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	})
	current, err := journal.Current(t.Context())
	if err != nil || !current {
		t.Fatalf("new journal is current=%v: %v", current, err)
	}
	return path, snapshot, journal
}

func requireSnapshotJournalChange(t *testing.T, journal *SnapshotJournal) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		current, err := journal.Current(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !current {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("journal did not observe the filesystem operation")
		}
		runtime.Gosched()
	}
}

func TestSnapshotJournalRejectsFileAndDirectoryChanges(t *testing.T) {
	tests := map[string]func(*testing.T, string){
		"write": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("package changed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"atomic replacement": func(t *testing.T, path string) {
			replacement := path + ".replacement"
			if err := os.WriteFile(replacement, []byte("package replaced\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		},
		"chmod": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o400); err != nil {
				t.Fatal(err)
			}
		},
		"create": func(t *testing.T, path string) {
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), "new.go"), []byte("package source\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"rename": func(t *testing.T, path string) {
			if err := os.Rename(path, path+".renamed"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			path, _, journal := trackedSnapshotFile(t)
			change(t, path)
			requireSnapshotJournalChange(t, journal)
			current, err := journal.Current(t.Context())
			if err != nil || current {
				t.Fatalf("dirty journal became current=%v: %v", current, err)
			}
		})
	}
}

func TestSnapshotJournalRevalidatesReadOnlyOpen(t *testing.T) {
	path, _, journal := trackedSnapshotFile(t)
	// #nosec G304 -- path belongs to this test's owned temporary fixture.
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	current, err := journal.Current(t.Context())
	if err != nil || !current {
		t.Fatalf("unchanged opened file is current=%v: %v", current, err)
	}
	current, err = journal.Current(t.Context())
	if err != nil || !current {
		t.Fatalf("self-open event was not drained: current=%v: %v", current, err)
	}
}

func TestSnapshotJournalRejectsHeldWritableOpen(t *testing.T) {
	path, _, journal := trackedSnapshotFile(t)
	// #nosec G304 -- path belongs to this test's owned temporary fixture.
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	}()
	current, err := journal.Current(t.Context())
	if err != nil || current {
		t.Fatalf("journal with a live writer is current=%v: %v", current, err)
	}
}

func TestSnapshotJournalCoversHardLinkAndWritableMapping(t *testing.T) {
	t.Run("hard link outside root", func(t *testing.T) {
		path, _, journal := trackedSnapshotFile(t)
		outside := filepath.Join(t.TempDir(), "outside.go")
		if err := os.Link(path, outside); err != nil {
			t.Fatal(err)
		}
		// #nosec G304 -- outside belongs to this test's owned temporary fixture.
		file, err := os.OpenFile(outside, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte{'P'}, 0); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		requireSnapshotJournalChange(t, journal)
	})
	t.Run("future writable mapping", func(t *testing.T) {
		path, _, journal := trackedSnapshotFile(t)
		// #nosec G304 -- path belongs to this test's owned temporary fixture.
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		mapping, err := unix.Mmap(int(file.Fd()), 0, len("package source\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		mapping[0] = 'P'
		if err := unix.Msync(mapping, unix.MS_SYNC); err != nil {
			t.Fatal(err)
		}
		if err := unix.Munmap(mapping); err != nil {
			t.Fatal(err)
		}
		requireSnapshotJournalChange(t, journal)
	})
}

func TestSnapshotJournalRejectsPreexistingWritableMapping(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	if err := os.WriteFile(path, []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path belongs to this test's owned temporary fixture.
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := unix.Mmap(int(file.Fd()), 0, len("package source\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Munmap(mapping); err != nil {
			t.Error(err)
		}
	}()
	_, journal, err := ScanTracked(t.Context(), testOptions(root), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if journal != nil {
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("tracked scan accepted a preexisting writable mapping")
	}
}

func TestSnapshotObservationCachesOnlyCurrentJournal(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	if err := os.WriteFile(path, []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := testOptions(root)
	initial, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	var scans atomic.Int64
	observer := NewSnapshotObservation(options, initial, func(Snapshot) { scans.Add(1) })
	t.Cleanup(observer.Close)
	first, err := observer.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second, err := observer.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if scans.Load() != 1 {
		if snapshotJournalFilesystem(root) {
			t.Fatal("snapshot observation did not retain a journal on a claimed supported filesystem")
		}
		t.Skip("filesystem does not support a retained snapshot journal")
	}
	if first.Revision != initial.Revision || second.Revision != initial.Revision {
		t.Fatal("unchanged observation changed revision")
	}
	if err := os.WriteFile(path, []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := observer.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if scans.Load() != 2 || changed.Revision == initial.Revision {
		t.Fatalf("changed observation scans=%d revision=%q", scans.Load(), changed.Revision)
	}
}

func TestSnapshotJournalRejectsLogicalRootAlias(t *testing.T) {
	physical := t.TempDir()
	if err := os.WriteFile(filepath.Join(physical, "source.go"), []byte("package source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(physical, alias); err != nil {
		t.Fatal(err)
	}
	_, journal, err := ScanTracked(t.Context(), testOptions(alias), Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if journal != nil {
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("tracked scan accepted a logical root alias")
	}
}
