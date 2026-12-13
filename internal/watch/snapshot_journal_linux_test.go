//go:build linux

package watch

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSnapshotJournalRejectsReplacedRootAncestor(t *testing.T) {
	base := t.TempDir()
	ancestor := filepath.Join(base, "ancestor")
	root := filepath.Join(ancestor, "root")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	_, journal, err := ScanTracked(t.Context(), testOptions(root), Snapshot{})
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
	if err := os.Rename(ancestor, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if current, err := journal.Current(t.Context()); err != nil || current {
		t.Fatalf("journal accepted a replacement root: current=%v err=%v", current, err)
	}
}

func TestSnapshotJournalRejectsNewNestedGoCandidate(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "existing")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	options := Options{Roots: []string{root}, Filters: []string{"-existing"}, GoCandidates: []string{filepath.Join(parent, "candidate")},
		MaxFiles: 10, MaxBytes: 1024, MaxRegistrations: 2}
	_, journal, err := ScanTracked(t.Context(), options, Snapshot{})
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
	candidate := options.GoCandidates[0]
	if err := os.Mkdir(candidate, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "provider.go"), []byte("package provider\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current, err := journal.Current(t.Context()); err != nil || current {
		t.Fatalf("journal missed a nested Go candidate: current=%v err=%v", current, err)
	}
}

func TestSnapshotJournalRejectsChangeBeforeFileWatch(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	before := []byte("package source\n")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.go")
	if err := os.Link(path, outside); err != nil {
		t.Fatal(err)
	}
	pinned, err := Pin(testOptions(root))
	if err != nil {
		t.Fatal(err)
	}
	journal := newPlatformSnapshotJournal(pinned)
	if journal == nil {
		if snapshotJournalFilesystem(root) {
			t.Fatal("snapshot journal setup failed on a claimed supported filesystem")
		}
		t.Skip("filesystem does not support the snapshot journal")
	}
	t.Cleanup(func() {
		if err := journal.close(); err != nil {
			t.Error(err)
		}
	})
	directory, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := directory.Lstat("source.go")
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := Fingerprint{Size: info.Size(), Digest: sha256.Sum256(before)}
	fingerprint.ReuseIdentity, _ = contentReuseIdentity(path, info)
	// An ordinary equal-size save via an outside alias keeps the original mtime.
	// Its events belong to the outside path and precede the inode watch.
	if err := os.WriteFile(outside, []byte("package update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(outside, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := journal.watchFile(t.Context(), directory, "source.go", path, info, info, fingerprint); err == nil {
		t.Fatal("file watch accepted a stale fingerprint")
	}
	if current, err := journal.current(t.Context()); err != nil || current {
		t.Fatalf("journal accepted old content at registration: current=%v err=%v", current, err)
	}
}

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

// Reading more files than one lease batch holds between two observations is
// not a change. Each observation either reuses the journal (no scan) or scans
// the checkout; a scan that returns the previous revision is a fallback. The
// test counts both, then checks that an edit hidden among the opens and a new
// file each still produce a scan with a new revision.
func TestSnapshotObservationRevalidatesManyReadOnlyOpensWithoutRescan(t *testing.T) {
	root := t.TempDir()
	paths := make([]string, 3*maxSimultaneousLeases+5)
	for index := range paths {
		paths[index] = filepath.Join(root, "f"+strconv.Itoa(index)+".go")
		write(t, paths[index], "package source\n")
	}
	options := testOptions(root)
	initial, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	var scans atomic.Int64
	observer := NewSnapshotObservation(options, initial, func(Snapshot) { scans.Add(1) })
	t.Cleanup(observer.Close)
	revision := initial.Revision
	observe := func(step string, wantScans int64, wantChanged bool) {
		t.Helper()
		snapshot, err := observer.Observe(t.Context())
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got := scans.Load(); got != wantScans {
			t.Fatalf("%s: %d scans, want %d", step, got, wantScans)
		}
		if changed := snapshot.Revision != revision; changed != wantChanged {
			t.Fatalf("%s: revision changed=%v, want %v", step, changed, wantChanged)
		}
		revision = snapshot.Revision
	}
	readAll := func() {
		t.Helper()
		for _, path := range paths {
			// #nosec G304 -- path belongs to this test's owned temporary fixture.
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	observe("first observation", 1, false)
	if _, err := observer.Observe(t.Context()); err != nil || scans.Load() != 1 {
		if snapshotJournalFilesystem(root) {
			t.Fatalf("snapshot observation did not retain a journal on a claimed supported filesystem: %v", err)
		}
		t.Skip("filesystem does not support a retained snapshot journal")
	}
	readAll()
	observe("read-only opens of every file", 1, false)
	readAll()
	observe("second round of read-only opens", 1, false)
	readAll()
	write(t, paths[2*maxSimultaneousLeases+1], "package changed\n")
	observe("edit among read-only opens", 2, true)
	observe("unchanged after the edit", 2, false)
	write(t, filepath.Join(root, "added.go"), "package source\n")
	observe("new file changes the selection", 3, true)
}

// The journal watches every directory that a link passes, so it can vouch for
// a checkout that contains links.
func TestSnapshotJournalCoversLinks(t *testing.T) {
	replaceLink := func(t *testing.T, link, target string) {
		t.Helper()
		next := link + ".next"
		if err := os.Symlink(target, next); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name   string
		change func(t *testing.T, root string)
	}{
		{"unchanged", nil},
		{"file target content", func(t *testing.T, root string) {
			write(t, filepath.Join(root, "filtered", "deep", "target.txt"), "changed")
		}},
		{"file link target", func(t *testing.T, root string) {
			replaceLink(t, filepath.Join(root, "file.txt"), "filtered/deep/other.txt")
		}},
		{"intermediate link target", func(t *testing.T, root string) {
			replaceLink(t, filepath.Join(root, "filtered", "jump"), "another")
		}},
		{"intermediate directory", func(t *testing.T, root string) {
			deep := filepath.Join(root, "filtered", "deep")
			if err := os.Rename(deep, deep+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(root, "filtered", "another"), deep); err != nil {
				t.Fatal(err)
			}
		}},
		{"new file in a linked directory", func(t *testing.T, root string) {
			write(t, filepath.Join(root, "directory", "new.txt"), "new")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for _, directory := range []string{"filtered/deep", "filtered/another", "directory"} {
				if err := os.MkdirAll(filepath.Join(root, directory), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"filtered/deep/target.txt", "filtered/deep/other.txt", "filtered/another/target.txt", "directory/file.txt"} {
				write(t, filepath.Join(root, name), "same")
			}
			symlink(t, "filtered/jump/target.txt", filepath.Join(root, "file.txt"))
			symlink(t, "deep", filepath.Join(root, "filtered", "jump"))
			symlink(t, "directory", filepath.Join(root, "linked"))
			options := testOptions(root)
			options.Filters = []string{"-filtered"}
			snapshot, journal, err := ScanTracked(t.Context(), options, Snapshot{})
			if err != nil {
				t.Fatal(err)
			}
			if !snapshot.HasAliases || snapshot.FileLink(filepath.Join(root, "file.txt")) != filepath.Join(root, "filtered", "deep", "target.txt") {
				t.Fatalf("inventory did not follow the links: %+v", snapshot.Entries)
			}
			if journal == nil {
				if snapshotJournalFilesystem(root) {
					t.Fatal("links cost the journal on a claimed supported filesystem")
				}
				t.Skip("filesystem does not support the snapshot journal")
			}
			t.Cleanup(func() {
				if err := journal.Close(); err != nil {
					t.Error(err)
				}
			})
			if test.change != nil {
				test.change(t, root)
			}
			if current, err := journal.Current(t.Context()); err != nil || current != (test.change == nil) {
				t.Fatalf("journal after the change: current=%v err=%v", current, err)
			}
		})
	}
}

// A link that leaves the read roots is also checked for nested checkouts,
// which the journal does not watch.
func TestSnapshotJournalRejectsLinkOutsideReadRoots(t *testing.T) {
	checkout := t.TempDir()
	root := filepath.Join(checkout, "module")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(checkout, "shared.txt"), "shared")
	symlink(t, "../shared.txt", filepath.Join(root, "link.txt"))
	options := testOptions(root)
	options.LinkRoot = checkout
	snapshot, journal, err := ScanTracked(t.Context(), options, Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if _, linked := snapshot.LinkedFile(filepath.Join(root, "link.txt")); !linked {
		t.Fatal("inventory did not use the link authority")
	}
	if journal != nil {
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("tracked scan kept a journal for a link outside the read roots")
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
