package watch

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func TestBulkSubtreeReuseWithAnIndependentAlias(t *testing.T) {
	root := parallelReuseTempDir(t)
	subtree := filepath.Join(root, "subtree")
	if err := os.MkdirAll(filepath.Join(subtree, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(subtree, directory), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	for index := range minimumParallelReuseEntries {
		directory := "a"
		if index >= minimumParallelReuseEntries/2 {
			directory = "b"
		}
		name := filepath.Join(subtree, directory, fmt.Sprintf("file-%03d.go", index))
		write(t, name, "package fixture\n")
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "one.go"), "package fixture\n")
	write(t, filepath.Join(root, "two.go"), "package fixture\n")
	alias := filepath.Join(root, "alias.go")
	if err := os.Symlink("one.go", alias); err != nil {
		t.Fatal(err)
	}
	options, err := Pin(Options{Roots: []string{root, subtree, filepath.Join(subtree, "a")}, Files: []string{subtree, filepath.Join(subtree, "a", "file-000.go")},
		MaxFiles: minimumParallelReuseEntries + 32, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	before, err := Scan(t.Context(), options)
	if err != nil || !before.HasAliases || before.reuseTree == nil {
		t.Fatalf("initial inventory: aliases=%v error=%v", before.HasAliases, err)
	}
	stable, err := ScanIndexedCheckout(t.Context(), options, before)
	if err != nil || stable.Revision != before.Revision || stable.Bytes != before.Bytes || !maps.Equal(stable.Entries, before.Entries) {
		t.Fatalf("repeat deferred proof: bytes=%d want %d error=%v", stable.Bytes, before.Bytes, err)
	}
	parent, err := safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	})
	if !shallowDirectoryFilesystem(parent) {
		t.Skip("temporary directory is not on APFS")
	}
	info, err := parent.Lstat("subtree")
	if err != nil {
		t.Fatal(err)
	}
	s := scanner{ctx: t.Context(), options: options, previous: before.Entries, subtrees: before.reuseTree,
		cutoff: time.Now().Add(-sourceModTimeCutoff), traversed: make(map[string]bool),
		result: Snapshot{Entries: make(map[string]Fingerprint)}, deferredSubtrees: make(map[string]int)}
	s.bulk.enableSubtreeWorkers()
	if !s.rootsShareDeepTraversal() {
		t.Fatal("ordinary nested roots should share the unfiltered checkout traversal")
	}
	index, found := s.bulkSubtreeIndex(subtree)
	if !found {
		t.Fatal("could not find the fully selected subtree")
	}
	s.options.MaxFiles = minimumParallelReuseEntries - 1
	if problem, ok := errors.AsType[*contract.Error](s.retainVerifiedSubtree(index)); !ok || problem.Data().Code != contract.CodeResourceExhausted {
		t.Fatalf("deferred proof exceeded the file limit: %v", problem)
	}
	s.options = options
	s.options.MaxBytes = 1
	if problem, ok := errors.AsType[*contract.Error](s.retainVerifiedSubtree(index)); !ok || problem.Data().Code != contract.CodeResourceExhausted {
		t.Fatalf("deferred proof exceeded the byte limit: %v", problem)
	}
	s.options = options
	if reused, err := s.reuseBulkSubtree(parent, "subtree", subtree, info, nil); !reused || err != nil {
		t.Fatalf("stable sibling subtree: reused=%v error=%v", reused, err)
	}
	if len(s.result.Entries) != 0 || s.observedEntryCount() < minimumParallelReuseEntries || s.result.Bytes == 0 {
		t.Fatalf("proof materialized %d entries, accounted for %d", len(s.result.Entries), s.observedEntryCount())
	}
	accounted := s.observedEntryCount()
	s.materializeSubtrees()
	if len(s.result.Entries) != accounted || s.deferredEntries != 0 {
		t.Fatalf("proof did not materialize %d accounted entries", accounted)
	}
	opened, err := parent.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	s.scopes = []scanScope{{logical: root, physical: root, base: scanRoot{root: parent, logical: root, physical: root}}}
	s.result = Snapshot{Entries: make(map[string]Fingerprint)}
	clear(s.traversed)
	if walked, err := s.walkBulkRoot(parent, opened, root, root, nil, false); !walked || err != nil ||
		len(s.result.Entries) != len(before.Entries)-1 || s.result.fileAliases.target(alias) != filepath.Join(root, "one.go") {
		t.Fatalf("root proof: walked=%v entries=%d error=%v", walked, len(s.result.Entries), err)
	}

	verifyChange := func(previous Snapshot) Snapshot {
		t.Helper()
		got, err := ScanIndexedCheckout(t.Context(), options, previous)
		if err != nil {
			t.Fatal(err)
		}
		full, err := Scan(t.Context(), options)
		if err != nil || got.Revision != full.Revision || got.Revision == previous.Revision ||
			got.Bytes != full.Bytes || !maps.Equal(got.Entries, full.Entries) {
			t.Fatalf("reused revision=%q full=%q previous=%q error=%v", got.Revision, full.Revision, previous.Revision, err)
		}
		return got
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("two.go", alias); err != nil {
		t.Fatal(err)
	}
	before = verifyChange(before)
	write(t, filepath.Join(subtree, "empty", "added.go"), "package added\n")
	verifyChange(before)
}
