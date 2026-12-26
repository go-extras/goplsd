package watch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func testOptions(root string) Options {
	return Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8}
}

// Poll observes the scope itself, as the owner of a set does before it
// delivers the changes.
func (s *Set) Poll(ctx context.Context, notify func(context.Context, []Event) error) error {
	s.mu.Lock()
	seed := newestBaseline(s.registrations)
	s.mu.Unlock()
	return s.poll(ctx, func(ctx context.Context) (Snapshot, error) { return ScanReuse(ctx, s.options, seed) }, notify)
}

func write(t *testing.T, path, value string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(path, []byte(value), 0o600), qt.IsNil)
}
func assertCode(t *testing.T, err error, code contract.Code) {
	t.Helper()
	failure, ok := errors.AsType[*contract.Error](err)
	c := qt.New(t)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, code)
}

func TestVanishedDirectoryEntryCanBeObservedAgain(t *testing.T) {
	c := qt.New(t)
	path := t.TempDir()
	root, err := os.OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	name := "preview.go"
	file := filepath.Join(path, name)
	write(t, file, "old")
	entry, err := root.Lstat(name)
	c.Assert(err, qt.IsNil)
	parent, err := root.Stat(".")
	c.Assert(err, qt.IsNil)
	scan := scanner{ctx: t.Context(), options: testOptions(path)}
	c.Assert(root.Remove(name), qt.IsNil)
	assertCode(t, scan.walk(root, name, file, file, []os.FileInfo{parent}, false, 0), contract.CodeNotReady)
	assertCode(t, scan.walkFile(root, name, file, file, entry, false), contract.CodeNotReady)
	assertCode(t, scan.walk(root, name, file, file, nil, false, 0), contract.CodeUnavailableRoot)
}

// A scan goes on if a file that has nothing to do with Go disappears or
// changes between the steps of its observation.
func TestScanGoesOnBesideChangingFiles(t *testing.T) {
	c := qt.New(t)
	path := t.TempDir()
	root, err := os.OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	file := filepath.Join(path, "run.log")
	write(t, file, "old")
	entry, err := root.Lstat("run.log")
	c.Assert(err, qt.IsNil)
	parent, err := root.Stat(".")
	c.Assert(err, qt.IsNil)
	options := testOptions(path)
	scan := scanner{ctx: t.Context(), options: options, reusePath: newContentReuseDomains(),
		result: Snapshot{Entries: make(map[string]Fingerprint)}}
	c.Assert(root.Remove("run.log"), qt.IsNil)
	c.Assert(scan.walk(root, "run.log", file, file, []os.FileInfo{parent}, false, 0), qt.IsNil)
	c.Assert(scan.walkFile(root, "run.log", file, file, entry, false), qt.IsNil)
	c.Assert(scan.result.Entries, qt.HasLen, 0)

	// Another file has the name now. The first one must exist until then, or
	// both could have the same inode number.
	write(t, file, "old")
	entry, err = root.Lstat("run.log")
	c.Assert(err, qt.IsNil)
	write(t, filepath.Join(path, "next.log"), "next")
	c.Assert(root.Rename("next.log", "run.log"), qt.IsNil)
	c.Assert(scan.walkFile(root, "run.log", file, file, entry, false), qt.IsNil)
	c.Assert(scan.result.Entries[file].NotRead(), qt.IsTrue)
	c.Assert(scan.result.Entries[file].Size, qt.Equals, int64(4))
	c.Assert(os.Remove(file), qt.IsNil)
	c.Assert(os.Mkdir(file, 0o700), qt.IsNil)
	clear(scan.result.Entries)
	assertCode(t, scan.walkFile(root, "run.log", file, file, entry, false), contract.CodePermissionDenied)
}

// A small file without a pause between its writes never makes a scan fail. The
// scan after the last write reads it again.
func TestScansBesideAWriter(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "a.go"), "package a\n")
	file := filepath.Join(root, "run.log")
	write(t, file, "")
	var stop atomic.Bool
	written := make(chan error, 1)
	go func() {
		log, err := os.OpenFile(file, os.O_WRONLY|os.O_TRUNC, 0) // #nosec G304 -- file is in the directory of the test.
		for i := int64(0); err == nil && !stop.Load(); i++ {
			_, err = log.WriteAt([]byte(strconv.FormatInt(i, 10)), i%4096)
			if err == nil && i%8 == 0 {
				temporary := filepath.Join(root, "run.tmp")
				err = errors.Join(os.WriteFile(temporary, nil, 0o600), os.Remove(temporary))
			}
		}
		written <- errors.Join(err, log.Close())
	}()
	options := testOptions(root)
	var last Snapshot
	unread := 0
	for i := range 400 {
		var err error
		var journal *SnapshotJournal
		if i%2 == 0 {
			last, err = ScanReuse(t.Context(), options, last)
		} else {
			last, journal, err = ScanTracked(t.Context(), options, last)
		}
		c.Assert(err, qt.IsNil)
		c.Assert(journal.Close(), qt.IsNil)
		c.Assert(last.Entries[file].Mode.IsRegular(), qt.IsTrue)
		if last.Entries[file].NotRead() {
			unread++
		}
	}
	stop.Store(true)
	c.Assert(<-written, qt.IsNil)
	c.Logf("%d of 400 scans did not read the file", unread)
	last, err := ScanReuse(t.Context(), options, last)
	c.Assert(err, qt.IsNil)
	c.Assert(last.Entries[file].NotRead(), qt.IsFalse)
}

// A scan can meet a Go file just when an editor saves it.
func TestDisturbedScans(t *testing.T) {
	disturbed := failure(contract.CodeNotReady, safefs.ErrChanged)
	for _, test := range []struct {
		name     string
		failures []error
		canceled bool
		scans    int
		want     error
	}{
		{name: "undisturbed", scans: 1},
		{name: "disturbed", failures: []error{disturbed, disturbed, disturbed, disturbed}, scans: 5},
		{name: "always disturbed", failures: slices.Repeat([]error{disturbed}, 9), scans: 5, want: disturbed},
		{name: "canceled", failures: []error{disturbed}, canceled: true, scans: 1, want: disturbed},
		{name: "unreadable", failures: []error{failure(contract.CodeUnavailableRoot, fs.ErrPermission)}, scans: 1, want: fs.ErrPermission},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.canceled {
				cancel()
			}
			scans := 0
			snapshot, err := untilUndisturbed(ctx, func() (Snapshot, error) {
				scans++
				if scans <= len(test.failures) {
					return Snapshot{}, test.failures[scans-1]
				}
				return Snapshot{Revision: "current"}, nil
			})
			c.Assert(scans, qt.Equals, test.scans)
			if test.want != nil {
				c.Assert(err, qt.ErrorIs, test.want)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(snapshot.Revision, qt.Equals, "current")
		})
	}
}

// Only a Go input that cannot be read makes a project unusable.
func TestUnreadableFiles(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the permissions do not stop this user")
	}
	c := qt.New(t)
	root := t.TempDir()
	secret, source := filepath.Join(root, "secret.env"), filepath.Join(root, "a.go")
	write(t, secret, "x")
	write(t, source, "package a\n")
	c.Assert(os.Chmod(secret, 0), qt.IsNil)
	snapshot, err := Scan(t.Context(), testOptions(root))
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries[secret].NotRead(), qt.IsTrue)
	c.Assert(os.Chmod(source, 0), qt.IsNil)
	_, err = Scan(t.Context(), testOptions(root))
	assertCode(t, err, contract.CodeUnavailableRoot)
}

// The size and the time prove a large file. A small one was only not read
// because it changed at that moment.
func TestReuseOfFilesWithoutContent(t *testing.T) {
	c := qt.New(t)
	path := t.TempDir()
	root, err := os.OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	for name, size := range map[string]int64{"small.log": 3, "large.log": maxIrrelevantBytes + 1} {
		write(t, filepath.Join(path, name), strings.Repeat("x", int(size)))
		info, err := root.Lstat(name)
		c.Assert(err, qt.IsNil)
		entry := Fingerprint{Digest: sizeDigest(size), Size: size, Mode: info.Mode(), Modified: info.ModTime()}
		cache := new(reuseParentCache)
		c.Check(cache.validateFile(t.Context(), root, name, filepath.Join(path, name), info, entry), qt.Equals, size > maxIrrelevantBytes)
	}
}

func TestInventoryTracksIgnoredEmbedAtomicAndExternalChanges(t *testing.T) {
	c := qt.New(t)
	root, replacement := t.TempDir(), t.TempDir()
	c.Assert(os.Mkdir(filepath.Join(root, "assets"), 0o700), qt.IsNil)
	write(t, filepath.Join(root, ".gitignore"), "assets/\n*.generated.go\n")
	write(t, filepath.Join(root, "assets", "data.bin"), "old")
	write(t, filepath.Join(root, "a.generated.go"), "package p\n")
	write(t, filepath.Join(replacement, "go.mod"), "module replacement\n")
	options := testOptions(root)
	options.Roots = append(options.Roots, replacement)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, filepath.Join(root, "replacement.tmp"), "new")
	c.Assert(os.Rename(filepath.Join(root, "replacement.tmp"), filepath.Join(root, "assets", "data.bin")), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(root, "a.generated.go")), qt.IsNil)
	c.Assert(os.Mkdir(filepath.Join(root, "new-package"), 0o700), qt.IsNil)
	write(t, filepath.Join(root, "new-package", "new.go"), "package newer\n")
	write(t, filepath.Join(replacement, "go.mod"), "module replacement\nreplace a => ../b\n")
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(before.Revision, qt.Not(qt.Equals), after.Revision)
	events := Diff(before, after)
	for _, want := range []Event{{PathURI(filepath.Join(root, "assets", "data.bin")), Changed}, {PathURI(filepath.Join(root, "a.generated.go")), Deleted}, {PathURI(filepath.Join(root, "new-package", "new.go")), Created}, {PathURI(filepath.Join(replacement, "go.mod")), Changed}} {
		c.Assert(events, qt.Contains, want, qt.Commentf("missing event %+v", want))
	}
}

func TestFingerprintEncodingKeepsPreviousRevisionPreimage(t *testing.T) {
	const path = "src/é:directory\n/input.go"
	entries := []Fingerprint{
		{Mode: os.ModeDir | 0o750, DirectoryIdentity: "device:inode"},
		{Digest: sha256.Sum256([]byte("fixture")), Size: 7, Mode: 0o600, Modified: time.Unix(-1234, 56789)},
	}
	buffer := make([]byte, 0, 160)
	for _, entry := range entries {
		want := fmt.Sprintf("%d:%s:%x:%d:%d:%d:%s\n", len(path), path, entry.Digest, entry.Size, entry.Mode, entry.Modified.UnixNano(), entry.DirectoryIdentity)
		buffer = appendFingerprint(buffer[:0], path, entry)
		if string(buffer) != want {
			t.Fatalf("fingerprint encoding changed: got %q, want %q", buffer, want)
		}
	}
}

func TestInventoryHashesChangesWithTheSameSizeAndModTime(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	name := filepath.Join(root, "source.go")
	write(t, name, "package a\n")
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	observed := before.Entries[name]
	write(t, name, "package b\n")
	c.Assert(os.Chtimes(name, observed.Modified, observed.Modified), qt.IsNil)
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	updated := after.Entries[name]
	c.Assert(updated.Size, qt.Equals, observed.Size)
	c.Assert(updated.Modified.Equal(observed.Modified), qt.IsTrue)
	c.Assert(updated.Digest, qt.Not(qt.Equals), observed.Digest)
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
}

func TestShallowInventoryObservesImmediateInputs(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	name := filepath.Join(root, "package.go")
	write(t, name, "package former\n")
	write(t, filepath.Join(root, "_ignored.go"), "ignored")
	write(t, filepath.Join(root, ".ignored"), "ignored")
	nested := filepath.Join(root, "nested")
	c.Assert(os.Mkdir(nested, 0o700), qt.IsNil)
	write(t, filepath.Join(nested, "child.go"), "not in this scope")
	options, err := Pin(Options{ShallowRoots: []string{root}, MaxFiles: 1, MaxBytes: 256, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(before.Entries, qt.HasLen, 1)
	c.Assert(before.Entries[name].Digest, qt.Equals, sha256.Sum256([]byte("package former\n")))
	write(t, filepath.Join(nested, "child.go"), "still outside this scope")
	same, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(same.Revision, qt.Equals, before.Revision)
	write(t, name, "package latter\n")
	observed := before.Entries[name]
	c.Assert(os.Chtimes(name, observed.Modified, observed.Modified), qt.IsNil)
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Entries[name].Size, qt.Equals, observed.Size)
	c.Assert(after.Entries[name].Modified.Equal(observed.Modified), qt.IsTrue)
	c.Assert(after.Entries[name].Digest, qt.Equals, sha256.Sum256([]byte("package latter\n")))
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
}

func TestInventoryBoundsFiltersNestedRootsAndSymlinks(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	for _, dir := range []string{"hidden", "hidden/keep", "node_modules", "child"} {
		c.Assert(os.MkdirAll(filepath.Join(root, dir), 0o700), qt.IsNil)
	}
	for _, file := range []string{"ok.go", "hidden/hide.go", "hidden/keep/keep.go", "node_modules/skip.go", "child/child.go"} {
		write(t, filepath.Join(root, file), "package p\n")
	}
	options := testOptions(root)
	options.Filters = []string{"-hidden", "+hidden/keep", "-**/node_modules"}
	options.ExcludedRoots = []string{filepath.Join(root, "child")}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	for _, file := range []string{"ok.go", "hidden/keep/keep.go"} {
		_, found := snapshot.Entries[filepath.Join(root, file)]
		c.Assert(found, qt.IsTrue)
	}
	for _, file := range []string{"hidden/hide.go", "node_modules/skip.go", "child/child.go"} {
		_, found := snapshot.Entries[filepath.Join(root, file)]
		c.Assert(found, qt.IsFalse)
	}
	child, err := Scan(t.Context(), testOptions(filepath.Join(root, "child")))
	c.Assert(err, qt.IsNil)
	_, found := child.Entries[filepath.Join(root, "child", "child.go")]
	c.Assert(found, qt.IsTrue)
	limited := options
	limited.MaxFiles = 1
	_, err = Scan(t.Context(), limited)
	assertCode(t, err, contract.CodeResourceExhausted)
	limited = options
	limited.MaxBytes = 1
	_, err = Scan(t.Context(), limited)
	assertCode(t, err, contract.CodeResourceExhausted)
	t.Run("escaping symlink", func(t *testing.T) {
		outside := t.TempDir()
		write(t, filepath.Join(outside, "foreign.go"), "package q\n")
		symlink(t, filepath.Join(outside, "foreign.go"), filepath.Join(root, "escape.go"))
		_, err := Scan(t.Context(), options)
		assertCode(t, err, contract.CodePermissionDenied)
	})
}

func TestStartupRegistrationRechecksPlanAndReleasesIt(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	old := time.Now().Add(-time.Hour)
	for i := range minimumParallelReuseEntries {
		name := filepath.Join(root, fmt.Sprintf("f%d.go", i))
		write(t, name, "package p\n")
		c.Assert(os.Chtimes(name, old, old), qt.IsNil)
	}
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	defer set.Close()
	drop := set.SeedStartup(before)
	c.Assert(set.startup != nil, qt.Equals, parallelReuseSupported())
	_, inventory, ok := set.Startup()
	c.Assert(ok, qt.IsTrue)
	c.Assert(inventory.Revision, qt.Equals, before.Revision)
	drop()
	c.Assert(set.startup, qt.IsNil)
	_, _, ok = set.Startup()
	c.Assert(ok, qt.IsFalse)

	drop = set.SeedStartup(before)
	name := filepath.Join(root, "first.go")
	write(t, name, "package first\n")
	raw := json.RawMessage(`{"watchers":[{"globPattern":"**/*.go"}]}`)
	c.Assert(set.Register("go", raw), qt.IsNil)
	c.Assert(set.startup, qt.IsNil)
	drop()
	first := set.registrations["go"].baseline
	c.Assert(first.Revision, qt.Not(qt.Equals), before.Revision)
	if parallelReuseSupported() {
		c.Assert(first.HashedBytes, qt.Equals, int64(len("package first\n")))
	}
	write(t, name, "package changed\n")
	var got []Event
	c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error {
		got = events
		return nil
	}), qt.IsNil)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(name), Changed}})
}

func TestSubscriptionsRegisterRetryDeliveryAndUnregister(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "old.go"), "package p\n")
	set, err := New(testOptions(root))
	c.Assert(err, qt.IsNil)
	defer set.Close()
	c.Assert(set.Register("go", json.RawMessage(`{"watchers":[{"globPattern":"**/*.go","kind":7}]}`)), qt.IsNil)
	write(t, filepath.Join(root, "old.go"), "package changed\n")
	write(t, filepath.Join(root, "created.go"), "package p\n")
	write(t, filepath.Join(root, "ignored.txt"), "ignore")
	var first []Event
	deliveryFailure := errors.New("lost notification")
	err = set.Poll(t.Context(), func(_ context.Context, events []Event) error { first = events; return deliveryFailure })
	c.Assert(err, qt.ErrorIs, deliveryFailure)
	logical, physical, degraded := set.Status()
	c.Assert(logical, qt.Equals, 1)
	c.Assert(physical, qt.Equals, 0)
	c.Assert(degraded, qt.IsTrue)
	var second []Event
	err = set.Poll(t.Context(), func(_ context.Context, events []Event) error {
		second = events
		// Registration callbacks may be served while a notification is sent.
		// Calling Status here catches lock inversion with the LSP callback path.
		_, _, _ = set.Status()
		return nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(second, qt.DeepEquals, first)
	c.Assert(second, qt.HasLen, 2)
	c.Assert(set.Unregister("go"), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(root, "old.go")), qt.IsNil)
	calls := 0
	c.Assert(set.Poll(t.Context(), func(context.Context, []Event) error { calls++; return nil }), qt.IsNil)
	c.Assert(calls, qt.Equals, 0)
}

func TestPollObservedRetainsChangesMadeDuringDelivery(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	first, second := filepath.Join(root, "first.go"), filepath.Join(root, "second.go")
	write(t, first, "package initial\n")
	write(t, second, "package initial\n")
	options := testOptions(root)
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	defer set.Close()
	scans := 0
	observe := func(ctx context.Context) (Snapshot, error) {
		scans++
		return Scan(ctx, options)
	}
	unexpected := func(context.Context, []Event) error { return errors.New("unexpected delivery") }
	initial, err := set.PollObserved(t.Context(), observe, unexpected)
	c.Assert(err, qt.IsNil)
	c.Assert(scans, qt.Equals, 1)
	c.Assert(initial.Revision, qt.Not(qt.Equals), "")
	c.Assert(set.Register("go", json.RawMessage(`{"watchers":[{"globPattern":"**/*.go"}]}`)), qt.IsNil)
	same, err := set.PollObserved(t.Context(), observe, unexpected)
	c.Assert(err, qt.IsNil)
	c.Assert(same.Revision, qt.Equals, initial.Revision)
	c.Assert(scans, qt.Equals, 2)

	write(t, first, "package first\n")
	lost := errors.New("delivery failed")
	var got []Event
	_, err = set.PollObserved(t.Context(), observe, func(_ context.Context, events []Event) error {
		got = events
		return lost
	})
	c.Assert(err, qt.ErrorIs, lost)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(first), Changed}})
	c.Assert(scans, qt.Equals, 3)
	got = nil
	seen, err := set.PollObserved(t.Context(), observe, func(_ context.Context, events []Event) error {
		got = events
		write(t, second, "package second\n")
		return nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(first), Changed}})
	c.Assert(scans, qt.Equals, 5)
	now, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(seen.Revision, qt.Equals, now.Revision)
	got = nil
	c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error {
		got = events
		return nil
	}), qt.IsNil)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(second), Changed}})
}

func TestSubscriptionPollSnapshotUsesSuppliedObservation(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	first := filepath.Join(root, "first.go")
	second := filepath.Join(root, "second.go")
	write(t, first, "package before\n")
	write(t, second, "package before\n")
	options := testOptions(root)
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	defer set.Close()
	c.Assert(set.Register("go", json.RawMessage(`{"watchers":[{"globPattern":"**/*.go","kind":7}]}`)), qt.IsNil)
	write(t, first, "package after\n")
	now, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)

	// A fresh scan would exceed this bound. PollSnapshot must only diff and
	// deliver the complete observation supplied by its owner.
	set.options.MaxFiles = 1
	var events []Event
	err = set.PollSnapshot(t.Context(), now, func(_ context.Context, got []Event) error {
		events = got
		return nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(events, qt.DeepEquals, []Event{{PathURI(first), Changed}})
}

func TestUnrelatedChanges(t *testing.T) {
	for _, test := range []struct {
		name string
		file string // changed, or created or removed in the other cases
		want bool
	}{
		{name: "log", file: "out/run.log", want: true},
		{name: "database", file: "app.db", want: true},
		{name: "Go source", file: "a.go"},
		{name: "left out Go source", file: "_a.go"},
		{name: "module file", file: "go.sum"},
		{name: "vendored modules", file: "vendor/modules.txt"},
		{name: "C header", file: "x.h"},
		{name: "template of the settings", file: "page.gotmpl"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			options := testOptions(root)
			set, err := New(options)
			c.Assert(err, qt.IsNil)
			defer set.Close()
			c.Assert(set.Register("go", json.RawMessage(`{"watchers":[{"globPattern":"**/*.{go,mod,sum,work,gotmpl}"}]}`)), qt.IsNil)
			file := filepath.Join(root, filepath.FromSlash(test.file))
			c.Assert(os.MkdirAll(filepath.Dir(file), 0o700), qt.IsNil)
			scan := func() Snapshot {
				snapshot, err := Scan(t.Context(), options)
				c.Assert(err, qt.IsNil)
				return snapshot
			}
			none := scan()
			write(t, file, "one\n")
			one := scan()
			write(t, file, "one\ntwo\n")
			two := scan()
			c.Check(set.Unrelated(one, two), qt.Equals, test.want)
			c.Check(set.Unrelated(none, one), qt.Equals, test.want)
			c.Check(set.Unrelated(two, none), qt.Equals, test.want)
			c.Check(set.Unrelated(two, two), qt.IsTrue)
		})
	}
}

// An empty vendor directory changes how the Go command finds packages.
func TestDirectoriesAreRelated(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	options := testOptions(root)
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.Mkdir(filepath.Join(root, "vendor"), 0o700), qt.IsNil)
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(set.Unrelated(before, before), qt.IsTrue)
	c.Check(set.Unrelated(before, after), qt.IsFalse)
	set.Close()
	c.Check(set.Unrelated(before, before), qt.IsFalse)
}

// A registration replaced from inside a notification keeps its own baseline,
// and the poll that delivered advances only the registrations it observed.
func TestReplacedRegistrationKeepsItsOwnBaseline(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	a, b := filepath.Join(root, "a.go"), filepath.Join(root, "b.go")
	write(t, a, "package first\n")
	write(t, b, "package first\n")
	set, err := New(testOptions(root))
	c.Assert(err, qt.IsNil)
	defer set.Close()
	register := func(id string) error {
		return set.Register(id, json.RawMessage(`{"watchers":[{"globPattern":"**/`+id+`.go"}]}`))
	}
	c.Assert(register("a"), qt.IsNil)
	write(t, a, "package second\n")
	write(t, b, "package second\n")
	c.Assert(register("b"), qt.IsNil)
	var first []Event
	var replaced error
	err = set.Poll(t.Context(), func(_ context.Context, events []Event) error {
		first = events
		replaced = errors.Join(set.Unregister("a"), os.WriteFile(a, []byte("package third\n"), 0o600), register("a"),
			os.WriteFile(b, []byte("package third\n"), 0o600))
		return nil
	})
	c.Assert(err, qt.IsNil)
	c.Assert(replaced, qt.IsNil)
	c.Assert(first, qt.DeepEquals, []Event{{PathURI(a), Changed}})
	var second []Event
	c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error { second = events; return nil }), qt.IsNil)
	c.Assert(second, qt.DeepEquals, []Event{{PathURI(b), Changed}})
}

func TestRelativeRegistrationsKindsAndGenerationCleanup(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	c.Assert(os.Mkdir(filepath.Join(root, "sub"), 0o700), qt.IsNil)
	write(t, filepath.Join(root, "sub", "existing.go"), "package p\n")
	options := testOptions(root)
	options.MaxRegistrations = 1
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	raw, err := json.Marshal(map[string]any{"watchers": []any{map[string]any{"globPattern": map[string]string{"baseUri": PathURI(filepath.Join(root, "sub")), "pattern": "*.go"}, "kind": 1}}})
	c.Assert(err, qt.IsNil)
	c.Assert(set.Register("first", raw), qt.IsNil)
	assertCode(t, set.Register("overflow", raw), contract.CodeResourceExhausted)
	write(t, filepath.Join(root, "sub", "existing.go"), "package changed\n")
	write(t, filepath.Join(root, "sub", "new.go"), "package p\n")
	var got []Event
	c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error { got = events; return nil }), qt.IsNil)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(filepath.Join(root, "sub", "new.go")), Created}})
	set.Close()
	logical, physical, _ := set.Status()
	c.Assert(logical, qt.Equals, 0)
	c.Assert(physical, qt.Equals, 0)
	assertCode(t, set.Register("late", raw), contract.CodeStaleGeneration)
}

// Disabling workspace discovery leaves the ancestor declaration outside the view.
func TestInactiveAncestorGoWorkRegistrationDoesNotWidenScope(t *testing.T) {
	c := qt.New(t)
	parent, outsider := t.TempDir(), t.TempDir()
	root := filepath.Join(parent, "module")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	work := filepath.Join(parent, "go.work")
	write(t, work, "go 1.26\n")
	raw := func(base, pattern string) json.RawMessage {
		c.Helper()
		data, err := json.Marshal(map[string]any{"watchers": []any{
			map[string]any{"globPattern": map[string]string{"baseUri": PathURI(base), "pattern": pattern}},
			map[string]string{"globPattern": "**/*.go"},
		}})
		c.Assert(err, qt.IsNil)
		return data
	}
	options := testOptions(root)
	options.FilterRoot = root
	automatic, err := New(options)
	c.Assert(err, qt.IsNil)
	t.Cleanup(automatic.Close)
	assertCode(t, automatic.Register("ancestor", raw(parent, "go.work")), contract.CodePermissionDenied)

	options.IgnoreAncestorGoWork = true
	disabled, err := New(options)
	c.Assert(err, qt.IsNil)
	t.Cleanup(disabled.Close)
	c.Assert(disabled.Register("ancestor", raw(parent, "go.work")), qt.IsNil)
	logical, _, degraded := disabled.Status()
	c.Assert(logical, qt.Equals, 1)
	c.Assert(degraded, qt.IsFalse)
	write(t, work, "go 1.27\n")
	source := filepath.Join(root, "new.go")
	write(t, source, "package p\n")
	var got []Event
	c.Assert(disabled.Poll(t.Context(), func(_ context.Context, events []Event) error { got = events; return nil }), qt.IsNil)
	c.Assert(got, qt.DeepEquals, []Event{{PathURI(source), Created}})
	c.Assert(disabled.Unregister("ancestor"), qt.IsNil)
	assertCode(t, disabled.Register("glob", raw(parent, "go.*")), contract.CodePermissionDenied)
	assertCode(t, disabled.Register("outside", raw(outsider, "go.work")), contract.CodePermissionDenied)
}

func TestURIAndGlobValidation(t *testing.T) {
	c := qt.New(t)
	path := filepath.Join(t.TempDir(), "space # %.go")
	actual, err := URIPath(PathURI(path))
	c.Assert(err, qt.IsNil)
	c.Assert(actual, qt.Equals, path)
	for _, uri := range []string{"https://example/a.go", "file://evil/a.go", "file:///a.go?query=x", "file:///a.go#fragment", "file:///a%00.go"} {
		_, err := URIPath(uri)
		assertCode(t, err, contract.CodeInvalidConfiguration)
	}
	for _, pattern := range []string{"{a,{b,c}}", "[broken", "../*.go", "{1..5}.go"} {
		_, err := compileGlob(pattern)
		c.Assert(err, qt.IsNotNil)
	}
	pattern, err := compileGlob("**/*.{go,mod}")
	c.Assert(err, qt.IsNil)
	c.Assert(pattern.MatchString("go.mod"), qt.IsTrue)
	c.Assert(pattern.MatchString("sub/x.go"), qt.IsTrue)
	c.Assert(pattern.MatchString("sub/x.txt"), qt.IsFalse)
}

func TestPinnedRootReplacementCannotWidenReadScope(t *testing.T) {
	for _, test := range []struct {
		name string
		link bool
	}{{"symlink replacement", true}, {"new directory", false}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			parent, outside := t.TempDir(), t.TempDir()
			root := filepath.Join(parent, "root")
			c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
			write(t, filepath.Join(root, "original.go"), "package original\n")
			write(t, filepath.Join(outside, "foreign.go"), "package foreign\n")
			options, err := Pin(testOptions(root))
			c.Assert(err, qt.IsNil)
			_, err = Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(os.Rename(root, filepath.Join(parent, "retired")), qt.IsNil)
			if test.link {
				symlink(t, outside, root)
			} else {
				c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
			}
			_, err = Scan(t.Context(), options)
			assertCode(t, err, contract.CodeUnavailableRoot)
		})
	}
}

func TestPinnedRootRejectsRelocatedAncestorEvenWithSameDirectory(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	parent := filepath.Join(base, "parent")
	root := filepath.Join(parent, "root")
	c.Assert(os.MkdirAll(root, 0o700), qt.IsNil)
	write(t, filepath.Join(root, "original.go"), "package original\n")
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	_, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	relocated := filepath.Join(base, "relocated")
	c.Assert(os.Rename(parent, relocated), qt.IsNil)
	symlink(t, relocated, parent)
	info, err := os.Stat(root)
	c.Assert(err, qt.IsNil)
	c.Assert(os.SameFile(options.bindings[root].info, info), qt.IsTrue)
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeUnavailableRoot)
}

func TestPinnedRootSupportsAnotherOpenDirectoryHandle(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "source.go"), "package example\n")
	// #nosec G304 -- This test opens only its own temporary directory to exercise shared-handle identity lookup.
	opened, err := os.Open(root)
	c.Assert(err, qt.IsNil)
	defer func() { c.Assert(opened.Close(), qt.IsNil) }()
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	_, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
}

func TestLargeDirectoryScanCompletesAndHonorsInventoryCapacity(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	for index := range 300 {
		write(t, filepath.Join(root, fmt.Sprintf("file-%03d.go", index)), "package example\n")
	}
	options := testOptions(root)
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries, qt.HasLen, 301)
	options.MaxFiles = 2
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeResourceExhausted)
}

func TestExternalConfigurationAndFutureVendorDirectoryRegistrations(t *testing.T) {
	c := qt.New(t)
	root, outside := t.TempDir(), t.TempDir()
	work := filepath.Join(outside, "go.work")
	vendor := filepath.Join(outside, "vendor")
	write(t, work, "go 1.25\n")
	options := testOptions(root)
	options.Files = []string{work, vendor}
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	defer set.Close()
	raw, err := json.Marshal(map[string]any{"watchers": []any{
		map[string]any{"globPattern": map[string]string{"baseUri": PathURI(outside), "pattern": "go.work"}},
		map[string]any{"globPattern": map[string]string{"baseUri": PathURI(vendor), "pattern": "**/*.go"}},
	}})
	c.Assert(err, qt.IsNil)
	c.Assert(set.Register("external", raw), qt.IsNil)
	write(t, work, "go 1.25\nuse ./m\n")
	c.Assert(os.Mkdir(vendor, 0o700), qt.IsNil)
	write(t, filepath.Join(vendor, "new.go"), "package vendor\n")
	var events []Event
	c.Assert(set.Poll(t.Context(), func(_ context.Context, observed []Event) error { events = observed; return nil }), qt.IsNil)
	c.Assert(events, qt.Contains, Event{URI: PathURI(work), Type: Changed})
	c.Assert(events, qt.Contains, Event{URI: PathURI(filepath.Join(vendor, "new.go")), Type: Created})
}

func TestFiltersUseSelectedRootAndAlwaysTrackConfiguration(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	child := filepath.Join(parent, ".worktrees", "child")
	c.Assert(os.MkdirAll(filepath.Join(child, "module", "ignored"), 0o700), qt.IsNil)
	write(t, filepath.Join(child, "keep.go"), "package p\n")
	write(t, filepath.Join(child, "module", "ignored", "keep.go"), "package p\n")
	write(t, filepath.Join(child, "go.mod"), "module child\n")
	options := testOptions(parent)
	options.Roots = append(options.Roots, child, filepath.Join(child, "module"))
	options.FilterRoot = child
	options.Filters = []string{"-.worktrees", "-ignored"}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	_, found := snapshot.Entries[filepath.Join(child, "keep.go")]
	c.Assert(found, qt.IsTrue)
	_, found = snapshot.Entries[filepath.Join(child, "module", "ignored", "keep.go")]
	c.Assert(found, qt.IsTrue)
	options.Filters = []string{"-", "+module/ignored"}
	options.Files = []string{filepath.Join(child, "go.mod")}
	snapshot, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	_, found = snapshot.Entries[filepath.Join(child, "go.mod")]
	c.Assert(found, qt.IsTrue)
}
