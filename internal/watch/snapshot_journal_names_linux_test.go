//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// A module cache download directory is watched only for the files a scope
// names in it. The go command creates and removes a temporary file there for
// every failed offline zip download; that must not make the snapshot stale,
// while the named files and the directory itself still must.
func TestSnapshotJournalIgnoresUnnamedSiblingsOfExplicitFiles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(t *testing.T, dir string)
		current bool
	}{
		{name: "temporary download file", current: true, change: func(t *testing.T, dir string) {
			path := filepath.Join(dir, "v1.0.0.zip123456.tmp")
			write(t, path, "partial")
			qt.New(t).Assert(os.Remove(path), qt.IsNil)
		}},
		{name: "named file appears", change: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "v1.0.0.ziphash"), "h1:")
		}},
		{name: "named file renamed into place", change: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "v1.0.0.ziphash123.tmp"), "h1:")
			qt.New(t).Assert(os.Rename(filepath.Join(dir, "v1.0.0.ziphash123.tmp"), filepath.Join(dir, "v1.0.0.ziphash")), qt.IsNil)
		}},
		{name: "directory renamed", change: func(t *testing.T, dir string) {
			qt.New(t).Assert(os.Rename(dir, dir+".old"), qt.IsNil)
		}},
		{name: "directory attributes", change: func(t *testing.T, dir string) {
			moved := time.Now().Add(-time.Hour)
			qt.New(t).Assert(os.Chtimes(dir, moved, moved), qt.IsNil)
		}},
		{name: "temporary file of another version", change: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "v2.0.0.zip123456.tmp"), "partial")
		}},
		{name: "temporary directory", change: func(t *testing.T, dir string) {
			qt.New(t).Assert(os.Mkdir(filepath.Join(dir, "v1.0.0.zip123456.tmp"), 0o700), qt.IsNil)
		}},
		{name: "file renamed to a temporary name", change: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "other"), "x")
			qt.New(t).Assert(os.Rename(filepath.Join(dir, "other"), filepath.Join(dir, "v1.0.0.zip123456.tmp")), qt.IsNil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			dir := filepath.Join(root, "cache", "download", "example.com", "m", "@v")
			c.Assert(os.MkdirAll(dir, 0o700), qt.IsNil)
			write(t, filepath.Join(dir, "v1.0.0.lock"), "")
			options := Options{Files: []string{filepath.Join(dir, "v1.0.0.partial"), filepath.Join(dir, "v1.0.0.ziphash")},
				MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8}
			_, journal, err := ScanTracked(t.Context(), options, Snapshot{})
			c.Assert(err, qt.IsNil)
			if journal == nil {
				if os.Getenv("GOPLSD_TEST_REQUIRE_FANOTIFY") == "1" {
					t.Fatal("the snapshot journal was unavailable")
				}
				t.Skip("the snapshot journal is unavailable on this file system")
			}
			t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
			current, err := journal.Current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.IsTrue)
			tc.change(t, dir)
			current, err = journal.Current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.Equals, tc.current)
		})
	}
}

// A shallow root's listing is part of its snapshot, so any new entry in it,
// whatever its name, makes the snapshot stale.
func TestSnapshotJournalShallowRootSeesEveryEntry(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "a.go"), "package a\n")
	options := Options{ShallowRoots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8}
	_, journal, err := ScanTracked(t.Context(), options, Snapshot{})
	c.Assert(err, qt.IsNil)
	if journal == nil {
		t.Skip("the snapshot journal is unavailable on this file system")
	}
	t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
	path := filepath.Join(root, "notes.zip123456.tmp")
	write(t, path, "x")
	c.Assert(os.Remove(path), qt.IsNil)
	current, err := journal.Current(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsFalse)
}

// A download directory keeps its filter only while every use of its watch
// names a tracked entry. Any other lookup in it, or a use that enumerates it,
// widens the watch to every entry for the life of the journal.
func TestSnapshotJournalWidensDownloadDirectoryForOtherUses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		use     func(journal *platformSnapshotJournal, dir string)
		current bool
	}{
		{name: "lookup of a tracked entry", current: true, use: func(journal *platformSnapshotJournal, dir string) {
			journal.watchDirectoryFor(dir, "v1.0.0.ziphash")
		}},
		{name: "lookup of another entry", use: func(journal *platformSnapshotJournal, dir string) {
			journal.watchDirectoryFor(dir, "go.mod")
		}},
		{name: "enumeration", use: func(journal *platformSnapshotJournal, dir string) {
			journal.watchDirectory(dir)
		}},
		{name: "enumeration then a tracked lookup", use: func(journal *platformSnapshotJournal, dir string) {
			journal.watchDirectory(dir)
			journal.watchDirectoryFor(dir, "v1.0.0.partial")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			dir := filepath.Join(t.TempDir(), "cache", "download", "example.com", "m", "@v")
			c.Assert(os.MkdirAll(dir, 0o700), qt.IsNil)
			options := Options{Files: []string{filepath.Join(dir, "v1.0.0.partial"), filepath.Join(dir, "v1.0.0.ziphash")},
				MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8}
			_, journal, err := ScanTracked(t.Context(), options, Snapshot{})
			c.Assert(err, qt.IsNil)
			if journal == nil {
				t.Skip("the snapshot journal is unavailable on this file system")
			}
			t.Cleanup(func() { c.Check(journal.Close(), qt.IsNil) })
			tc.use(journal.platform, dir)
			path := filepath.Join(dir, "v1.0.0.zip123456.tmp")
			write(t, path, "partial")
			c.Assert(os.Remove(path), qt.IsNil)
			current, err := journal.Current(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.Equals, tc.current)
		})
	}
}

// A directory that a shallow root, a Go candidate or a deep root also covers,
// or that holds a scope file other than a .ziphash or .partial entry, is never
// filtered.
func TestDownloadDirectoriesExcludeSharedBases(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "@v")
	qt.New(t).Assert(os.MkdirAll(dir, 0o700), qt.IsNil)
	files := []string{filepath.Join(dir, "v1.0.0.partial"), filepath.Join(dir, "v1.0.0.ziphash")}
	for _, tc := range []struct {
		name     string
		options  Options
		filtered bool
	}{
		{name: "only download entries", options: Options{Files: files}, filtered: true},
		{name: "another file", options: Options{Files: append(slices.Clone(files), filepath.Join(dir, "go.mod"))}},
		{name: "shallow root", options: Options{Files: files, ShallowRoots: []string{dir}}},
		{name: "deep root", options: Options{Files: files, Roots: []string{filepath.Dir(dir)}}},
		{name: "go candidate", options: Options{Files: files, GoCandidates: []string{filepath.Join(dir, "pkg")}}},
		{name: "nested file", options: Options{Files: []string{filepath.Join(dir, "sub", "v1.0.0.ziphash")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			tc.options.MaxFiles, tc.options.MaxBytes, tc.options.MaxRegistrations = 1000, 1<<20, 8
			options, err := Pin(tc.options)
			c.Assert(err, qt.IsNil)
			_, filtered := downloadDirectories(options)[filepath.Clean(dir)]
			c.Assert(filtered, qt.Equals, tc.filtered)
		})
	}
}

func TestTransientDownloadNames(t *testing.T) {
	directory := downloadDirectory{names: map[string]bool{"v1.ziphash": true, "v1.partial": true}, versions: map[string]bool{"v1": true}}
	for _, tc := range []struct {
		name      string
		mask      uint32
		transient bool
	}{
		{name: "v1.zip123.tmp", mask: unix.IN_CREATE, transient: true},
		{name: "v1.zip123.tmp", mask: unix.IN_DELETE, transient: true},
		{name: "v1.zip123.tmp", mask: unix.IN_CLOSE_WRITE, transient: true},
		{name: "v1.zip123.tmp", mask: unix.IN_MOVED_FROM, transient: true},
		{name: "v1.zip123.tmp", mask: unix.IN_MOVED_TO},
		{name: "v1.zip123.tmp", mask: unix.IN_CREATE | unix.IN_ISDIR},
		{name: "v1.zip123.tmp", mask: unix.IN_DELETE_SELF},
		{name: "v1.zip.tmp", mask: unix.IN_CREATE},
		{name: "v1.zip12a.tmp", mask: unix.IN_CREATE},
		{name: "v1.zip123.TMP", mask: unix.IN_CREATE},
		{name: "v1.ZIP123.tmp", mask: unix.IN_CREATE},
		{name: "v2.zip123.tmp", mask: unix.IN_CREATE},
		{name: "v1.ziphash", mask: unix.IN_CREATE},
		{name: "v1.partial", mask: unix.IN_DELETE},
		{name: "v1.zip", mask: unix.IN_MOVED_TO},
		{name: ".zip123.tmp", mask: unix.IN_CREATE},
		{name: "", mask: unix.IN_ATTRIB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qt.New(t).Assert(transientDownload(directory, tc.mask, tc.name), qt.Equals, tc.transient)
		})
	}
	qt.New(t).Assert(transientDownload(downloadDirectory{}, unix.IN_CREATE, "v1.zip123.tmp"), qt.IsFalse)
}
