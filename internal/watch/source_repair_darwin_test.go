package watch

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestOneSourceRepairMatchesFullInventory(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	for i := range 12 {
		dir := filepath.Join(root, fmt.Sprintf("p%02d", i))
		c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
		for j := range 24 {
			write(t, filepath.Join(dir, fmt.Sprintf("f%02d.go", j)), "package p\nfunc Value() int { return 1 }\n")
		}
	}
	selected := filepath.Join(root, "p00", "f00.go")
	other := filepath.Join(root, "p11", "f01.go")
	stamp := time.Unix(1600000000, 0)
	c.Assert(os.Chtimes(selected, stamp, stamp), qt.IsNil)
	old, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(old.reuseTree, qt.IsNotNil)
	fingerprint := old.Entries[selected]
	if fingerprint.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		t.Skip("filesystem does not expose a reusable generation")
	}

	write(t, selected, "package p\nfunc Value() int { return 2 }\n")
	c.Assert(os.Chtimes(selected, stamp, stamp), qt.IsNil)
	verify := func(previous Snapshot) Snapshot {
		t.Helper()
		next, reused, err := reuseOneChangedSource(t.Context(), options, previous)
		c.Assert(err, qt.IsNil)
		c.Assert(reused, qt.IsTrue)
		exact, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil)
		c.Assert(next.Revision, qt.Equals, exact.Revision)
		c.Assert(next.Entries, qt.DeepEquals, exact.Entries)
		c.Assert(next.HashedBytes, qt.Equals, next.Entries[selected].Size)
		return next
	}
	seen := verify(old)
	c.Assert(old.Entries[selected], qt.Equals, fingerprint)
	c.Assert(seen.Revision, qt.Not(qt.Equals), old.Revision)
	write(t, selected, "package p\nfunc Value() int { return 100 }\n")
	seen = verify(seen)
	write(t, selected, "package p\nfunc Value() int { return 3 }\n")
	write(t, other, "package p\nfunc Value() int { return 4 }\n")
	_, reused, err := reuseOneChangedSource(t.Context(), options, seen)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	latest, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, selected, "package p\nfunc Value() int { return 5 }\n")
	write(t, filepath.Join(root, "p10", "new.go"), "package p\n")
	_, reused, err = reuseOneChangedSource(t.Context(), options, latest)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	latest, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	temp := filepath.Join(filepath.Dir(selected), ".atomic-save")
	write(t, temp, "package p\nfunc Value() int { return 800 }\n")
	c.Assert(os.Rename(temp, selected), qt.IsNil)
	afterRename := verify(latest)
	c.Assert(afterRename.Entries[selected].ReuseIdentity, qt.Not(qt.Equals), latest.Entries[selected].ReuseIdentity)
	link := filepath.Join(filepath.Dir(selected), ".alias")
	c.Assert(os.Symlink(other, link), qt.IsNil)
	c.Assert(os.Rename(link, selected), qt.IsNil)
	_, reused, err = reuseOneChangedSource(t.Context(), options, afterRename)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
}

func TestIndexedCheckoutSourceProofFallback(t *testing.T) {
	root := parallelReuseTempDir(t)
	options := testOptions(root)
	for i := range 12 {
		dir := filepath.Join(root, fmt.Sprintf("p%02d", i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for j := range 24 {
			write(t, filepath.Join(dir, fmt.Sprintf("f%02d.go", j)), "package p\n")
		}
	}
	prior, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(root, "p02", "f00.go"), filepath.Join(root, "p08", "f00.go")
	for _, path := range []string{first, second} {
		write(t, path, "package a\n")
	}
	expected, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ScanIndexedCheckout(t.Context(), options, prior)
	if err != nil || got.Revision != expected.Revision || !maps.Equal(got.Entries, expected.Entries) {
		t.Fatalf("multi-file fallback: %v", err)
	}
	// A prior proof with a larger budget may not authorize the same inputs.
	limited := options
	limited.MaxBytes = got.Bytes - 1
	if _, err := ScanIndexedCheckout(t.Context(), limited, got); err == nil {
		t.Fatal("accepted over-budget snapshot")
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := ScanIndexedCheckout(canceled, options, got); err == nil {
		t.Fatal("accepted canceled proof")
	}
}

func TestIndexedCheckoutChangedScope(t *testing.T) {
	root := parallelReuseTempDir(t)
	opts := testOptions(root)
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(root, fmt.Sprintf("f%d.go", i)), "package p\n")
	}
	baseline, err := Scan(t.Context(), opts)
	if err != nil || baseline.reuseTree == nil {
		t.Fatalf("initial manifest: %v", err)
	}
	extra := parallelReuseTempDir(t)
	write(t, filepath.Join(extra, "added.go"), "package added\n")
	opts.ShallowRoots = []string{extra}
	for _, name := range []string{"unchanged", "changed"} {
		t.Run(name, func(t *testing.T) {
			if name == "changed" {
				write(t, filepath.Join(root, "f0.go"), "package updated\n")
			}
			want, err := Scan(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ScanIndexedCheckout(t.Context(), opts, baseline)
			if err != nil || got.Revision != want.Revision || !maps.Equal(got.Entries, want.Entries) {
				t.Fatalf("changed scope: got %d entries, want %d, error %v", len(got.Entries), len(want.Entries), err)
			}
		})
	}
}

func TestDataGenerationMatchesObservedFile(t *testing.T) {
	root := parallelReuseTempDir(t)
	left, right := filepath.Join(root, "left"), filepath.Join(root, "right")
	write(t, left, "left")
	write(t, right, "right")
	info, err := os.Lstat(left)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := contentReuseIdentity(left, info); !ok {
		t.Skip("filesystem does not expose a reusable generation")
	}
	if _, ok := contentReuseIdentity(right, info); ok {
		t.Fatal("accepted generation of a different file")
	}
}

func TestIndexedCheckoutDirectoryGenerationOnly(t *testing.T) {
	root := parallelReuseTempDir(t)
	opts, err := Pin(testOptions(root))
	if err != nil {
		t.Fatal(err)
	}
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(root, fmt.Sprintf("f%d.go", i)), "package p\n")
	}
	prior, err := Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	old := prior.Entries[root]
	transient := filepath.Join(root, "transient")
	write(t, transient, "temporary")
	if err := os.Remove(transient); err != nil {
		t.Fatal(err)
	}
	full, err := Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if old.ReuseIdentity == ([reuseIdentitySize]byte{}) || old.ReuseIdentity == full.Entries[root].ReuseIdentity {
		t.Skip("filesystem does not expose a changed directory generation")
	}
	got, reused, err := reuseOneChangedSource(t.Context(), opts, prior)
	if err != nil || !reused || got.Revision != full.Revision || got.Revision != prior.Revision ||
		got.Bytes != full.Bytes || !maps.Equal(got.Entries, full.Entries) || prior.Entries[root] != old {
		t.Fatalf("directory-only repair failed to match full scan: reused=%v, error=%v", reused, err)
	}
}

func TestIndexedCheckoutRequiresFullDigestForDeepRoot(t *testing.T) {
	root := parallelReuseTempDir(t)
	opts := testOptions(root)
	opts.ShallowRoots, opts.Roots = opts.Roots, nil
	opts = opts.WithUnselectedGoHeaders(nil)
	path := filepath.Join(root, "input.go")
	write(t, path, "package p\nfunc Value() int { return 1 }\n")
	prior, err := Scan(t.Context(), opts)
	if err != nil || prior.Entries[path].HeaderBytes == 0 {
		t.Fatalf("expected shallow header proof, got %v", err)
	}
	opts.Roots, opts.ShallowRoots = opts.ShallowRoots, nil
	want, err := Scan(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ScanIndexedCheckout(t.Context(), opts, prior)
	if err != nil || got.Revision != want.Revision || !maps.Equal(got.Entries, want.Entries) {
		t.Fatalf("deep root reused a shallow header: %v", err)
	}
}
