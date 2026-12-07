package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFixedGoHeadersKeepTheInventoryProof(t *testing.T) {
	root := parallelReuseTempDir(t)
	full := filepath.Join(root, "full.go")
	options, err := Pin(Options{
		ShallowRoots: []string{root}, MaxFiles: minimumParallelReuseEntries + 2, MaxBytes: 1 << 20, MaxRegistrations: 1,
	}.WithUnselectedGoHeaders([]string{full}))
	if err != nil {
		t.Fatal(err)
	}
	stable := time.Now().Add(-time.Hour)
	for index := range minimumParallelReuseEntries + 1 {
		path := full
		if index > 0 {
			path = filepath.Join(root, fmt.Sprintf("input-%03d.go", index))
		}
		write(t, path, "package p\nfunc Value() int { return 1 }\n")
		if err := os.Chtimes(path, stable, stable); err != nil {
			t.Fatal(err)
		}
	}
	header := filepath.Join(root, "input-001.go")
	initial, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if initial.reuseTree == nil || initial.Entries[header].HeaderBytes == 0 || initial.Entries[full].HeaderBytes != 0 {
		t.Fatal("expected a retained inventory with both header and full digests")
	}
	fixed, prepared := options.FixGoHeaders(initial)
	if !options.SamePinnedScope(initial.reuseTree.scope) || !fixed.SamePinnedScope(prepared.reuseTree.scope) {
		t.Fatal("fixing headers must bind a new manifest without mutating the observation")
	}
	limited := options
	limited.MaxFiles--
	_, mismatched := limited.FixGoHeaders(initial)
	if mismatched.reuseTree != initial.reuseTree {
		t.Fatal("rebound a manifest to a different file budget")
	}
	current, err := ScanReuse(t.Context(), fixed, prepared)
	if err != nil || current.Revision != initial.Revision || current.HashedBytes != 0 {
		t.Fatalf("fixed headers: hashed %d bytes, revision equal %t, error %v",
			current.HashedBytes, current.Revision == initial.Revision, err)
	}

	write(t, header, "package q\nfunc Value() int { return 1 }\n")
	changed, err := ScanReuse(t.Context(), fixed, current)
	if err != nil || changed.Revision == initial.Revision {
		t.Fatalf("changed header: revision equal %t, error %v", changed.Revision == initial.Revision, err)
	}
	if changed.Entries[header].HeaderBytes != initial.Entries[header].HeaderBytes ||
		changed.Entries[header].Digest == initial.Entries[header].Digest {
		t.Fatal("the changed header was not read under its fixed boundary")
	}
}
