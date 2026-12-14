package watch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestCheckoutWalkFrontier(t *testing.T) {
	c := qt.New(t)
	_, _, snap, _ := smallLeafFixture(t, 128, 2)
	tree := snap.reuseTree
	c.Assert(singleBulkTree(tree), qt.IsTrue)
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
