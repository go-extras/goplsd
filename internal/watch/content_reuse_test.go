//go:build linux || darwin

package watch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestScanReuseFencesUnchangedSameStatAndReplacementContent(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	name := filepath.Join(root, "source.go")
	write(t, name, "package a\n")
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)

	initial, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(initial.HashedBytes, qt.Equals, int64(len("package a\n")))
	limited := options
	limited.MaxBytes = int64(len("package a\n") - 1)
	_, err = ScanReuse(t.Context(), limited, initial)
	assertCode(t, err, contract.CodeResourceExhausted)
	unchanged, err := ScanReuse(t.Context(), options, initial)
	c.Assert(err, qt.IsNil)
	c.Assert(unchanged.Revision, qt.Equals, initial.Revision)
	c.Assert(unchanged.HashedBytes, qt.Equals, int64(len("package a\n")))

	observed := unchanged.Entries[name]
	write(t, name, "package b\n")
	c.Assert(os.Chtimes(name, observed.Modified, observed.Modified), qt.IsNil)
	changed, err := ScanReuse(t.Context(), options, unchanged)
	c.Assert(err, qt.IsNil)
	c.Assert(changed.HashedBytes, qt.Equals, int64(len("package b\n")))
	c.Assert(changed.Entries[name].Digest, qt.Equals, sha256.Sum256([]byte("package b\n")))
	c.Assert(changed.Revision, qt.Not(qt.Equals), unchanged.Revision)

	replacement := filepath.Join(root, "replacement")
	write(t, replacement, "package c\n")
	c.Assert(os.Chtimes(replacement, observed.Modified, observed.Modified), qt.IsNil)
	c.Assert(os.Rename(replacement, name), qt.IsNil)
	replaced, err := ScanReuse(t.Context(), options, changed)
	c.Assert(err, qt.IsNil)
	c.Assert(replaced.HashedBytes, qt.Equals, int64(len("package c\n")))
	c.Assert(replaced.Entries[name].Digest, qt.Equals, sha256.Sum256([]byte("package c\n")))
	c.Assert(replaced.Revision, qt.Not(qt.Equals), changed.Revision)
}

func TestScanReuseAcceptsOldSameStatContentByOwnerPolicy(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	name := filepath.Join(root, "source.go")
	write(t, name, "package a\n")
	old := time.Now().Add(-3 * time.Second)
	c.Assert(os.Chtimes(name, old, old), qt.IsNil)
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	initial, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, name, "package b\n")
	c.Assert(os.Chtimes(name, old, old), qt.IsNil)
	unchanged, err := ScanReuse(t.Context(), options, initial)
	c.Assert(err, qt.IsNil)
	c.Assert(unchanged.Revision, qt.Equals, initial.Revision)
	c.Assert(unchanged.Entries[name].Digest, qt.Equals, initial.Entries[name].Digest)
}

// The manager polls every native context each second. A poll must prove an
// unchanged scope from metadata and read only the files that changed, while
// events stay relative to each registration's own baseline.
func TestSubscriptionPollsRehashOnlyChangedFiles(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	const source, edited, rewritten = "package p\n", "package changed\n", "package CHANGED\n"
	old := time.Now().Add(-time.Minute)
	for _, name := range []string{"a.go", "b.go"} {
		path := filepath.Join(root, name)
		write(t, path, source)
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
	}
	set, err := New(testOptions(root))
	c.Assert(err, qt.IsNil)
	defer set.Close()
	watchers := json.RawMessage(`{"watchers":[{"globPattern":"**/*.go","kind":7}]}`)
	baseline := func(id string) Snapshot {
		set.mu.Lock()
		defer set.mu.Unlock()
		return set.registrations[id].baseline
	}
	poll := func(delivery error) ([]Event, error) {
		var events []Event
		err := set.Poll(t.Context(), func(_ context.Context, got []Event) error { events = got; return delivery })
		return events, err
	}
	c.Assert(set.Register("go", watchers), qt.IsNil)
	c.Assert(baseline("go").HashedBytes, qt.Equals, int64(2*len(source)))

	events, err := poll(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(events, qt.IsNil)
	c.Assert(baseline("go").HashedBytes, qt.Equals, int64(0))

	// A future modification time keeps the file young however slow the host is.
	changed := filepath.Join(root, "a.go")
	young := time.Now().Add(time.Hour)
	write(t, changed, edited)
	c.Assert(os.Chtimes(changed, young, young), qt.IsNil)
	lost := errors.New("lost notification")
	first, err := poll(lost)
	c.Assert(err, qt.ErrorIs, lost)
	c.Assert(first, qt.DeepEquals, []Event{{PathURI(changed), Changed}})
	second, err := poll(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(second, qt.DeepEquals, first)
	c.Assert(baseline("go").HashedBytes, qt.Equals, int64(len(edited)))

	// With no registration left there is nothing to scan from.
	c.Assert(set.Unregister("go"), qt.IsNil)
	c.Assert(set.Register("again", watchers), qt.IsNil)
	c.Assert(baseline("again").HashedBytes, qt.Equals, int64(len(edited)+len(source)))

	write(t, changed, rewritten)
	c.Assert(os.Chtimes(changed, young, young), qt.IsNil)
	events, err = poll(nil)
	c.Assert(err, qt.IsNil)
	c.Assert(events, qt.DeepEquals, []Event{{PathURI(changed), Changed}})
	c.Assert(baseline("again").Entries[changed].Digest, qt.Equals, sha256.Sum256([]byte(rewritten)))
}
