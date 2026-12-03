package watch

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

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
	opts.ShallowRoots, opts.Roots = opts.Roots, nil
	rediscovered, err := ScanIndexedCheckout(t.Context(), opts, got)
	if err != nil || rediscovered.Revision != prior.Revision || !maps.Equal(rediscovered.Entries, prior.Entries) {
		t.Fatalf("shallow root skipped header discovery: %v", err)
	}
}

func TestIndexedFallbackCannotRetainDigestAcrossGenerationChange(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	path := filepath.Join(root, "f.go")
	write(t, path, "package p\n")
	opts, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	before, err := Scan(t.Context(), opts)
	c.Assert(err, qt.IsNil)
	old := before.Entries[path]
	if old.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		t.Skip("filesystem does not expose a reusable generation")
	}
	// The descriptor read finished with the old bytes. Change the same inode
	// before the scanner is allowed to attach a generation to that digest.
	afterRead, err := os.Lstat(path)
	c.Assert(err, qt.IsNil)
	write(t, path, "package q\n")
	c.Assert(os.Chtimes(path, old.Modified, old.Modified), qt.IsNil)
	scan := scanner{ctx: t.Context(), options: opts, reusePath: newContentReuseDomains(), result: Snapshot{Entries: make(map[string]Fingerprint)}}
	err = scan.recordHashedFile(path, path, afterRead, old)
	assertCode(t, err, contract.CodeNotReady)
	c.Assert(scan.result.Entries, qt.HasLen, 0)
	got, err := ScanIndexedCheckout(t.Context(), opts, before)
	c.Assert(err, qt.IsNil)
	c.Assert(got.Entries[path].Digest, qt.Equals, sha256.Sum256([]byte("package q\n")))
}
