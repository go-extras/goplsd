//go:build darwin || linux

package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func TestInitialReadsMatchSerialInventory(t *testing.T) {
	c := qt.New(t)
	f := newLinkedCheckout(t)
	for i := range 48 {
		dir := filepath.Join(f.client, fmt.Sprintf("p%02d", i))
		c.Assert(os.MkdirAll(filepath.Join(dir, "nested"), 0o700), qt.IsNil)
		write(t, filepath.Join(dir, "nested", "input.go"), fmt.Sprintf("package p%d\n", i))
		symlink(t, "../../tests/ex/example_test.go", filepath.Join(dir, "linked.go"))
	}
	// A forced configuration scope overlaps a subset of the root. One
	// file is selected only by that scope, the other by both scans.
	f.options.Filters = []string{"-p01/nested"}
	f.options.Files = []string{f.path("client/p01"), f.path("client/p45/linked.go")}
	// An empty, non-nil previous map walks serially and has no reusable digests.
	want, err := ScanReuse(t.Context(), f.options, Snapshot{Entries: map[string]Fingerprint{}})
	c.Assert(err, qt.IsNil)
	c.Assert(want.GoAliases, qt.IsTrue)
	c.Assert(want.Entries, qt.HasLen, 2+4*48)
	f.options.MaxFiles = len(want.Entries)
	f.options.MaxBytes = want.Bytes
	got, err := Scan(t.Context(), f.options)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Revision, qt.Equals, want.Revision)
	c.Assert(got.Entries, qt.DeepEquals, want.Entries)
	c.Assert(got.SameFileLinks(want), qt.IsTrue)
	c.Assert(got.GoAliases, qt.IsTrue)
	c.Assert(got.Bytes, qt.Equals, want.Bytes)
	c.Assert(got.HashedBytes, qt.Equals, want.Bytes)
}

func TestInitialReadsJoinBeforeOtherRoots(t *testing.T) {
	c := qt.New(t)
	f := newLinkedCheckout(t)
	nested := f.path("client/module")
	c.Assert(os.Mkdir(nested, 0o700), qt.IsNil)
	for i := range 96 {
		write(t, filepath.Join(nested, fmt.Sprintf("p%02d.go", i)), "package p\n")
	}
	symlink(t, "../../tests/ex/example_test.go", filepath.Join(nested, "p97.go"))
	later := f.path("tests/ex")
	write(t, filepath.Join(later, "later.go"), "package ex\n")
	options := f.options
	options.Roots = []string{f.client, nested, later}
	options.Files = []string{filepath.Join(nested, "p62.go")}
	want, err := ScanReuse(t.Context(), options, Snapshot{Entries: map[string]Fingerprint{}})
	c.Assert(err, qt.IsNil)
	c.Assert(want.GoAliases, qt.IsTrue)
	c.Assert(want.Entries[filepath.Join(later, "later.go")].Size, qt.Equals, int64(len("package ex\n")))
	options.MaxFiles, options.MaxBytes = len(want.Entries), want.Bytes
	got, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Revision, qt.Equals, want.Revision)
	c.Assert(got.Entries, qt.DeepEquals, want.Entries)
	c.Assert(got.GoAliases, qt.IsTrue)
	c.Assert(got.SameFileLinks(want), qt.IsTrue)
	c.Assert(got.HashedBytes, qt.Equals, want.HashedBytes)
	for _, limit := range []string{"files", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			limited := options
			if limit == "files" {
				limited.MaxFiles--
			} else {
				limited.MaxBytes--
			}
			got, err := Scan(t.Context(), limited)
			assertCode(t, err, contract.CodeResourceExhausted)
			qt.New(t).Assert(got.Entries, qt.IsNil)
		})
	}
}

func TestInitialReadsShareLimitsAcrossSiblings(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	const files = 256
	for i := range files {
		write(t, filepath.Join(root, fmt.Sprintf("f%03d", i)), "ab")
	}
	options := testOptions(root)
	options.MaxFiles, options.MaxBytes = files+1, 2*files
	got, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Entries, qt.HasLen, files+1)
	for _, limit := range []string{"files", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			limited := options
			if limit == "files" {
				limited.MaxFiles--
			} else {
				limited.MaxBytes--
			}
			got, err := Scan(t.Context(), limited)
			assertCode(t, err, contract.CodeResourceExhausted)
			qt.New(t).Assert(got.Entries, qt.IsNil)
		})
	}
}

func TestInitialReadRefusesGrowthAfterReservation(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	file := filepath.Join(root, "input.go")
	write(t, file, "package p\n")
	parent, err := safefs.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(parent.Close(), qt.IsNil) }()
	before, err := parent.Lstat("input.go")
	c.Assert(err, qt.IsNil)
	write(t, file, "package changed\n")
	options := testOptions(root)
	s := scanner{ctx: t.Context(), options: options, reusePath: newContentReuseDomains(),
		initial: &initialReads{files: options.MaxFiles, bytes: options.MaxBytes},
		result:  Snapshot{Entries: make(map[string]Fingerprint)}}
	err = s.walkFile(parent, "input.go", file, file, before, false)
	assertCode(t, err, contract.CodeNotReady)
	c.Assert(err, qt.ErrorIs, safefs.ErrChanged)
	c.Assert(s.result.Entries, qt.HasLen, 0)
}

func TestInitialReadsJoinCanceledChild(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "one.go"), "package p\n")
	parent, err := safefs.OpenRoot(root)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(parent.Close(), qt.IsNil) }()
	// Force the only child onto a reader with an already canceled
	// context. The directory owner must join it and return its error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pool := &initialReads{idle: make(chan *scanner, 1)}
	reader := &scanner{ctx: ctx, initial: pool}
	pool.idle <- reader
	owner := scanner{ctx: t.Context(), initial: pool}
	err = owner.readInitialDirectory(parent, root, root, nil)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(pool.idle, qt.HasLen, 1)
	c.Assert(<-pool.idle, qt.Equals, reader)
}
