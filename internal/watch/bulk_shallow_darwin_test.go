package watch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestShallowObservationRechecksDirectoryAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged directory access checks")
	}
	c := qt.New(t)
	path := parallelReuseTempDir(t)
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(path, fmt.Sprintf("input-%03d.go", i)), "package p\n")
	}
	options, err := Pin(Options{ShallowRoots: []string{path}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	initial, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	observer := NewSnapshotObservation(options, initial, nil)
	t.Cleanup(observer.Close)
	for range 2 {
		snapshot, err := observer.Observe(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(snapshot.Revision, qt.Equals, initial.Revision)
	}
	info, err := os.Lstat(path)
	c.Assert(err, qt.IsNil)
	// #nosec G204 -- The fixed system tool changes only the directory created by this test.
	c.Assert(exec.Command("/bin/chmod", "+a", "everyone deny list", path).Run(), qt.IsNil)
	t.Cleanup(func() {
		// #nosec G204 -- Remove the test ACL from the same owned temporary directory.
		c.Check(exec.Command("/bin/chmod", "-N", path).Run(), qt.IsNil)
	})
	after, err := os.Lstat(path)
	c.Assert(err, qt.IsNil)
	c.Check(after.Mode(), qt.Equals, info.Mode())
	_, err = observer.Observe(t.Context())
	c.Check(err, qt.IsNotNil)
}

func TestSplitBulkProofsLiveForOneObservation(t *testing.T) {
	manifest := &reuseManifest{bulkShallow: map[string]int{"bulk": 0, "unsplit": 1}}
	for _, base := range []string{"bulk", "bulk", "bulk", "small", "small", "unsplit"} {
		manifest.nodes = append(manifest.nodes, reuseManifestNode{base: base, subtreeSize: 1})
	}
	partitions := [][]int{{0}, {1}, {2, 3}, {4, 5}}
	for _, current := range []bool{false, true} {
		shared := splitBulkProofs(manifest, partitions)
		if len(shared) != 1 || shared["bulk"] == nil {
			t.Fatal("only split bulk directories should share a proof")
		}
		var workers sync.WaitGroup
		var calls atomic.Int32
		for range 3 {
			workers.Go(func() {
				result := shared["bulk"].check(func() bool { calls.Add(1); return current })
				if result != current {
					t.Errorf("got %t, want %t", result, current)
				}
			})
		}
		workers.Wait()
		if calls.Load() != 1 {
			t.Errorf("got %d bulk attempts in one observation", calls.Load())
		}
	}
}
