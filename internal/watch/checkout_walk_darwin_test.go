package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestCheckoutBranchWorkers(t *testing.T) {
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	old := time.Now().Add(-time.Hour)
	for i := range minimumParallelReuseEntries {
		dir := filepath.Join(root, fmt.Sprintf("branch-%d", i%4), fmt.Sprintf("pkg-%03d", i))
		c.Assert(os.MkdirAll(dir, 0o700), qt.IsNil)
		// Exercise both sides of the leaf limit inside delegated subtrees.
		files := 1
		if i < 4 {
			files = maxLeafFiles + i%2
		}
		for n := range files {
			path := filepath.Join(dir, fmt.Sprintf("file-%02d.go", n))
			write(t, path, "package leaf\n")
			c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 2048, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	snap, err := ScanIndexedCheckout(t.Context(), options, Snapshot{})
	c.Assert(err, qt.IsNil)
	tree := snap.reuseTree
	c.Assert(singleBulkTree(tree), qt.IsTrue)
	for procs, want := range map[int]int{1: 1, 4: 4, 6: 6, 8: 4, 10: 5, 16: 4} {
		c.Check(checkoutRootWorkers(tree, procs), qt.Equals, want)
	}
	check := func(want bool) {
		t.Helper()
		observed, reused, err := reuseCheckoutSnapshot(t.Context(), options, snap)
		c.Assert(err, qt.IsNil)
		c.Assert(reused, qt.Equals, want)
		if want {
			c.Check(observed.Revision, qt.Equals, snap.Revision)
			c.Check(observed.HashedBytes, qt.Equals, int64(0))
		}
	}
	check(true)
	for i := range 4 {
		dir := filepath.Join(root, fmt.Sprintf("branch-%d", i), fmt.Sprintf("pkg-%03d", i))
		file := filepath.Join(dir, fmt.Sprintf("file-%02d.go", maxLeafFiles+i%2-1))
		mode := snap.Entries[file].Mode.Perm()
		c.Assert(os.Chmod(file, mode^0o100), qt.IsNil)
		check(false)
		c.Assert(os.Chmod(file, mode), qt.IsNil)
		check(true)
		added := filepath.Join(dir, "extra.go")
		write(t, added, "package leaf\n")
		check(false)
		c.Assert(os.Remove(added), qt.IsNil)
		check(true)
	}

	// A mismatched record only identifies a file to read. A second edit
	// must still prevent acceptance of the single-source successor.
	path := filepath.Join(root, "branch-2", "pkg-002", "file-00.go")
	write(t, path, "package changed\n")
	keepRacy(t, path)
	edit := &checkoutEdit{bytes: snap.Bytes}
	_, current, err := reuseSnapshot(t.Context(), options, snap, 4, edit)
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsFalse)
	c.Assert(edit.missed.Load(), qt.Not(qt.Equals), int32(0))
	c.Assert(tree.nodes[edit.missed.Load()].path, qt.Equals, path)
	c.Assert(edit.path, qt.Equals, path)
	updated, ok, err := edit.verify(t.Context(), options, snap)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	want, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(updated.Revision, qt.Equals, want.Revision)
	c.Check(checkoutRootWorkers(updated.reuseTree, 6), qt.Equals, 0)
	c.Check(checkoutRootWorkers(want.reuseTree, 6), qt.Equals, 0)
	c.Check(checkoutRootWorkers(tree, 6), qt.Equals, 6)
	stamp := updated.Entries[path].Modified
	write(t, path, "package another\n")
	c.Assert(os.Chtimes(path, stamp, stamp), qt.IsNil)
	again, ok, err := reuseCheckoutSnapshot(t.Context(), options, updated)
	c.Assert(err, qt.IsNil)
	c.Assert(ok, qt.IsTrue)
	c.Check(again.Entries[path].Digest, qt.Not(qt.Equals), updated.Entries[path].Digest)
	write(t, filepath.Join(root, "branch-1", "pkg-001", "file-00.go"), "package extra\n")
	check(false)
}

func TestCheckoutWalkFrontier(t *testing.T) {
	c := qt.New(t)
	_, _, snap, _ := smallLeafFixture(t, 128, 2)
	tree := snap.reuseTree
	c.Assert(singleBulkTree(tree), qt.IsTrue)
	c.Check(checkoutRootWorkers(tree, 6), qt.Equals, 0)
	for _, row := range []struct {
		name   string
		active int64
		procs  int
		split  bool
	}{
		{"ordinary observation", 0, 4, true},
		{"one checkout", 1, 4, true},
		{"two requests on six processors", 2, 6, false},
		{"two full worker sets fit", 2, 8, true},
		{"third walk keeps the parent", 3, 8, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := qt.New(t)
			frontier, prefixes := reuseFrontier(tree, keepCheckoutTogether(row.active, row.procs), row.procs)
			if row.split {
				c.Check(prefixes, qt.DeepEquals, tree.roots)
				c.Check(frontier, qt.HasLen, 129)
			} else {
				c.Check(frontier, qt.DeepEquals, tree.roots)
				c.Check(prefixes, qt.HasLen, 0)
			}
		})
	}
	other := *tree
	other.roots = []int{0, 1}
	c.Check(singleBulkTree(&other), qt.IsFalse)
	other.roots = tree.roots
	other.subtrees = true
	c.Check(singleBulkTree(&other), qt.IsFalse)
}

// Observe the scheduler while the actual checkout scanner is running.
// The scan may call Err concurrently from its partition workers.
type checkoutWalkContext struct {
	context.Context
	peers int64
	seen  atomic.Bool
}

func (ctx *checkoutWalkContext) Err() error {
	if activeCheckoutWalks.Load() > ctx.peers {
		ctx.seen.Store(true)
	}
	return ctx.Context.Err()
}

func TestPeriodicCheckoutLeavesParallelismForRequests(t *testing.T) {
	c := qt.New(t)
	_, root, snap, _ := smallLeafFixture(t, 128, 2)
	options := snap.reuseTree.scope
	observer := NewCheckoutSnapshotObservation(options, snap, nil)
	t.Cleanup(observer.Close)
	ctx := &checkoutWalkContext{Context: t.Context(), peers: activeCheckoutWalks.Load()}
	c.Assert(observer.pollScan, qt.IsNotNil)
	unchanged, err := observer.pollScan(ctx)
	c.Assert(err, qt.IsNil)
	c.Check(ctx.seen.Load(), qt.IsFalse)
	c.Check(unchanged.Revision, qt.Equals, snap.Revision)
	c.Check(unchanged.HashedBytes, qt.Equals, int64(0))
	_, err = observer.scan(ctx)
	c.Assert(err, qt.IsNil)
	c.Check(ctx.seen.Load(), qt.IsTrue)

	file := filepath.Join(root.Name(), "pkg-120", "input-0.go")
	keepRacy(t, file)
	young, err := observer.ObservePoll(t.Context())
	c.Assert(err, qt.IsNil)
	write(t, file, "package edit\n")
	stamp := young.Entries[file].Modified
	c.Assert(os.Chtimes(file, stamp, stamp), qt.IsNil)
	edited, err := observer.ObservePoll(t.Context())
	c.Assert(err, qt.IsNil)
	want, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Check(edited.Revision, qt.Equals, want.Revision)
	c.Check(edited.Entries[file].Digest, qt.Not(qt.Equals), young.Entries[file].Digest)
	c.Check(activeCheckoutWalks.Load(), qt.Equals, ctx.peers)
}

func TestOverlappingCheckoutWalksCheckEachRevision(t *testing.T) {
	c := qt.New(t)
	_, root, snap, _ := smallLeafFixture(t, 128, 2)
	// Reserve the other walks' slots without relying on I/O timing.
	peers := int64(max(1, runtime.GOMAXPROCS(0)/maximumParallelReuseWorkers))
	activeCheckoutWalks.Add(peers)
	defer activeCheckoutWalks.Add(-peers)
	options := snap.reuseTree.scope
	observer := NewCheckoutSnapshotObservation(options, snap, nil)
	t.Cleanup(observer.Close)
	ctx := &checkoutWalkContext{Context: t.Context(), peers: peers}
	current, err := observer.scan(ctx)
	c.Assert(err, qt.IsNil)
	c.Check(ctx.seen.Load(), qt.IsTrue)
	c.Check(activeCheckoutWalks.Load(), qt.Equals, peers)
	c.Check(current.Revision, qt.Equals, snap.Revision)
	c.Check(current.HashedBytes, qt.Equals, int64(0))

	file := filepath.Join(root.Name(), "pkg-120", "input-0.go")
	keepRacy(t, file)
	young, err := observer.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	write(t, file, "package edit\n")
	stamp := young.Entries[file].Modified
	c.Assert(os.Chtimes(file, stamp, stamp), qt.IsNil)
	edited, err := observer.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	c.Check(edited.Revision, qt.Not(qt.Equals), young.Revision)
	c.Check(edited.Entries[file].Digest, qt.Not(qt.Equals), young.Entries[file].Digest)

	added := filepath.Join(root.Name(), "pkg-001", "new.go")
	write(t, added, "package leaf\n")
	changed, err := observer.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	c.Check(changed.Revision, qt.Not(qt.Equals), edited.Revision)
	_, found := changed.Entries[added]
	c.Check(found, qt.IsTrue)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = reuseCheckoutSnapshot(canceled, options, snap)
	c.Check(err, qt.IsNotNil)
	c.Check(activeCheckoutWalks.Load(), qt.Equals, peers)
}
