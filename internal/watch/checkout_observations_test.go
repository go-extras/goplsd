package watch

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"

	qt "github.com/frankban/quicktest"
)

func pinnedScope(t *testing.T, root string) Options {
	t.Helper()
	options, err := Pin(testOptions(root))
	qt.New(t).Assert(err, qt.IsNil)
	return options
}

func TestCheckoutObservationsShareTheScansOfOneScope(t *testing.T) {
	c := qt.New(t)
	root, other := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "a.go")
	write(t, path, "package a\n")
	write(t, filepath.Join(other, "b.go"), "package b\n")
	var checkouts CheckoutObservations
	var first, second, apart atomic.Int32
	count := func(scans *atomic.Int32) func(Snapshot) { return func(Snapshot) { scans.Add(1) } }
	options := pinnedScope(t, root)
	c.Assert(checkouts.Observed(options), qt.IsFalse)
	index := checkouts.Observe(options, Snapshot{}, count(&first))
	editor := checkouts.Observe(pinnedScope(t, root), Snapshot{}, count(&second))
	elsewhere := checkouts.Observe(pinnedScope(t, other), Snapshot{}, count(&apart))
	defer elsewhere.Close()
	c.Assert(checkouts.Observed(options), qt.IsTrue)
	c.Assert(checkouts.shared, qt.HasLen, 2)

	before, err := index.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(before.HashedBytes, qt.Equals, int64(len("package a\n")))
	same, err := editor.ObservePoll(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(same.Revision, qt.Equals, before.Revision)
	// Each user learns of every scan, whoever asked for it.
	c.Assert(first.Load() > 0, qt.IsTrue)
	c.Assert(second.Load(), qt.Equals, first.Load())
	c.Assert(apart.Load(), qt.Equals, int32(0))

	write(t, path, "package changed\n")
	after, err := editor.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)

	// The other users keep the observation when one of them leaves.
	scans := first.Load()
	index.Close()
	_, err = index.Observe(t.Context())
	c.Assert(err, qt.ErrorIs, context.Canceled)
	write(t, path, "package again\n")
	again, err := editor.Observe(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(again.Revision, qt.Not(qt.Equals), after.Revision)
	c.Assert(first.Load(), qt.Equals, scans)
	editor.Close()
	c.Assert(checkouts.Observed(options), qt.IsFalse)
	c.Assert(checkouts.shared, qt.HasLen, 1)
}

func TestCheckoutObservationsBeginWithAGivenInventory(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "a.go"), "package a\n")
	options := pinnedScope(t, root)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	var checkouts CheckoutObservations
	observation := checkouts.Observe(options, first, nil)
	defer observation.Close()
	got, err := observation.ObserveUndisturbed(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(got.Revision, qt.Equals, first.Revision)
}

// A replaced root is another scope, although its path is the same.
func TestCheckoutObservationsDoNotShareAReplacedRoot(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	var checkouts CheckoutObservations
	old := checkouts.Observe(pinnedScope(t, root), Snapshot{}, nil)
	defer old.Close()
	c.Assert(os.Rename(root, filepath.Join(parent, "old")), qt.IsNil)
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	options := pinnedScope(t, root)
	c.Assert(checkouts.Observed(options), qt.IsFalse)
	current := checkouts.Observe(options, Snapshot{}, nil)
	defer current.Close()
	c.Assert(checkouts.shared, qt.HasLen, 2)
}

// A caller of one user never gets a scan that another user has started before.
// A canceled caller does not end the scan for the others.
func TestCheckoutObservationsNeverLendAnOlderScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		options := pinnedScope(t, t.TempDir())
		var checkouts CheckoutObservations
		index := checkouts.Observe(options, Snapshot{}, nil)
		editor := checkouts.Observe(options, Snapshot{}, nil)
		var changed atomic.Bool
		read, proceed := make(chan struct{}), make(chan struct{})
		var scans atomic.Int32
		for shared := range checkouts.shared {
			shared.observation.pollScan = nil
			shared.observation.scan = func(context.Context) (Snapshot, error) {
				snapshot := Snapshot{Revision: "old"}
				if changed.Load() {
					snapshot.Revision = "new"
				}
				if scans.Add(1) == 1 {
					close(read)
					<-proceed
				}
				return snapshot, nil
			}
		}
		observe := func(ctx context.Context, observation *Observation[Snapshot]) (<-chan Snapshot, <-chan error) {
			snapshots, failures := make(chan Snapshot, 1), make(chan error, 1)
			go func() {
				snapshot, err := observation.ObserveUndisturbed(ctx)
				snapshots <- snapshot
				failures <- err
			}()
			return snapshots, failures
		}
		earlier, earlierErr := observe(t.Context(), index)
		<-read
		changed.Store(true)
		canceled, cancel := context.WithCancel(t.Context())
		_, canceledErr := observe(canceled, editor)
		later, laterErr := observe(t.Context(), editor)
		synctest.Wait()
		cancel()
		c.Assert(<-canceledErr, qt.ErrorIs, context.Canceled)
		synctest.Wait()
		c.Assert(later, qt.HasLen, 0)
		close(proceed)
		c.Assert((<-earlier).Revision, qt.Equals, "old")
		c.Assert(<-earlierErr, qt.IsNil)
		c.Assert((<-later).Revision, qt.Equals, "new")
		c.Assert(<-laterErr, qt.IsNil)
		c.Assert(scans.Load(), qt.Equals, int32(2))
		index.Close()
		editor.Close()
	})
}
