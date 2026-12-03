package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestDeepBulkProofExercisesStableProductionInventory(t *testing.T) {
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-3 * time.Second)
	const filesPerDirectory = 16
	for index := range minimumParallelReuseEntries / filesPerDirectory {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("package-%02d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for index := range minimumParallelReuseEntries {
		path := filepath.Join(root, fmt.Sprintf("package-%02d", index/filesPerDirectory), fmt.Sprintf("file-%03d.go", index))
		write(t, path, "package fixture\n")
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 32,
		MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := Scan(t.Context(), options)
	if err != nil || baseline.reuseTree == nil {
		t.Fatalf("initial inventory: %v", err)
	}
	rootIndex := -1
	for index, node := range baseline.reuseTree.nodes {
		if node.path == root {
			rootIndex = index
			break
		}
	}
	if rootIndex < 0 || !new(bulkDirectoryProof).canMatchDeep(baseline.reuseTree, rootIndex) {
		t.Fatal("stable APFS root is not eligible for the deep bulk proof")
	}
	directory, err := safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if !shallowDirectoryFilesystem(directory) {
		if err := directory.Close(); err != nil {
			t.Fatal(err)
		}
		t.Skip("temporary directory is not on APFS")
	}
	opened, err := directory.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	proof := new(bulkDirectoryProof)
	matched := proof.matchesDeepTree(t.Context(), directory, opened, baseline.reuseTree, baseline.Entries,
		rootIndex, time.Now().Add(-sourceModTimeCutoff))
	if closeErr := directory.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !matched {
		t.Fatal("deep bulk proof rejected a stable APFS inventory")
	}
	current, err := ScanReuse(t.Context(), options, baseline)
	if err != nil || current.Revision != baseline.Revision || current.HashedBytes != 0 {
		t.Fatalf("stable production reuse: revision=%q hashed=%d error=%v", current.Revision, current.HashedBytes, err)
	}

	changed := filepath.Join(root, "package-00", "file-000.go")
	write(t, changed, "package changed_longer\n")
	if err := os.Chtimes(changed, old, old); err != nil {
		t.Fatal(err)
	}
	directory, err = safefs.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	opened, err = directory.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	matched = new(bulkDirectoryProof).matchesDeepTree(t.Context(), directory, opened, baseline.reuseTree,
		baseline.Entries, rootIndex, time.Now().Add(-sourceModTimeCutoff))
	if closeErr := directory.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if matched {
		t.Fatal("deep bulk tree proof accepted a stable size change")
	}
	after, err := ScanReuse(t.Context(), options, current)
	if err != nil || after.Revision == current.Revision {
		t.Fatalf("stable size change was not observed: revision=%q error=%v", after.Revision, err)
	}
}
