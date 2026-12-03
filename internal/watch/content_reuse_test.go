//go:build linux || darwin

package watch

import (
	"crypto/sha256"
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
