//go:build linux

package manager

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func indexedAndNative(t *testing.T) (*Manager, *Lease, *Lease) {
	t.Helper()
	spec := fixture(t, "index")
	spec.Indexed = true
	spec.ReadRoots = []string{spec.Root}
	m := newTestManager(t, &fakeFactory{register: true}, nil)
	ix := acquire(t, m, spec, "index-client")
	spec.Key, spec.ContextID, spec.ShardKey, spec.Indexed = "native", "native", "keeper", false
	return m, ix, acquire(t, m, spec, "native-client")
}

// Two contexts and an editor session of one checkout walk it once. Their loads,
// the subscriptions and the requests then ask the watches.
func TestUsersOfACheckoutWalkItOnce(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	for _, status := range m.Status().Contexts {
		if status.FullScans == watch.FullScansFilesystem {
			t.Skip("the system cannot watch this directory")
		}
	}
	c.Assert(m.checkouts.Observed(index.entry.watchOptions), qt.IsTrue)
	editor := m.ObserveCheckout(native.entry.watchOptions, nil)
	defer editor.Close()
	inventory, err := editor.ObserveUndisturbed(t.Context())
	c.Assert(err, qt.IsNil)
	answer, _, err := search(t, native)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "initial")
	c.Assert(m.Status().IndexedInventoryScans, qt.Equals, uint64(1))

	path := filepath.Join(native.entry.spec.Root, "data.txt")
	c.Assert(os.WriteFile(path, []byte("updated"), 0o600), qt.IsNil)
	answer, _, err = search(t, native)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "updated")
	changed, err := editor.ObserveUndisturbed(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(changed.Revision, qt.Not(qt.Equals), inventory.Revision)
}

func TestCheckoutKeepsItsObservationForTheOtherContext(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	owner := index.entry.indexedInventory
	c.Assert(index.Release(), qt.IsNil)
	c.Assert(m.Drain(t.Context(), index.entry.spec.ShardKey, "evict-index"), qt.IsNil)
	_, err := owner.Observe(t.Context())
	c.Assert(err, qt.ErrorIs, context.Canceled)
	scans := m.Status().IndexedInventoryScans
	path := filepath.Join(native.entry.spec.Root, "data.txt")
	c.Assert(os.WriteFile(path, []byte("newer"), 0o600), qt.IsNil)
	answer, _, err := search(t, native)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "newer")
	c.Assert(m.Status().IndexedInventoryScans, qt.Equals, scans)
	c.Assert(native.Release(), qt.IsNil)
	c.Assert(m.Drain(t.Context(), "keeper", "evict-native"), qt.IsNil)
	c.Assert(m.checkouts.Observed(native.entry.watchOptions), qt.IsFalse)
}

func TestContextWithMoreRootsHasItsOwnObservation(t *testing.T) {
	c := qt.New(t)
	m, _, native := indexedAndNative(t)
	extra := t.TempDir()
	path := filepath.Join(extra, "extra.go")
	c.Assert(os.WriteFile(path, []byte("package extra"), 0o600), qt.IsNil)
	wider := native.entry.spec
	wider.Key, wider.ContextID = "wider", "wider"
	wider.ReadRoots = []string{wider.Root, extra}
	second := acquire(t, m, wider, "wider-client")
	snapshot, err := m.scan(t.Context(), second.entry)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries[path].Digest, qt.Equals, sha256.Sum256([]byte("package extra")))
	snapshot, err = m.scan(t.Context(), native.entry)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries[path], qt.Equals, watch.Fingerprint{})
	c.Assert(snapshot.Entries[filepath.Join(wider.Root, "data.txt")].Digest, qt.Equals, sha256.Sum256([]byte("initial")))
}
