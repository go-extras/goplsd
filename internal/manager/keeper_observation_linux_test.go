//go:build linux

package manager

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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

func TestKeeperUsesIndexedObservationUntilEviction(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	ctx := t.Context()
	owner := index.entry.indexedInventory
	_, err := owner.Observe(ctx)
	c.Assert(err, qt.IsNil)
	var fallback atomic.Int32
	replaceNativeInventory(t, native, func(ctx context.Context) (watch.Snapshot, error) {
		fallback.Add(1)
		return watch.Scan(ctx, native.entry.watchOptions)
	})
	path := filepath.Join(native.entry.spec.Root, "data.txt")
	for _, text := range []string{"initial", "updated"} {
		if text != "initial" {
			c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
		}
		answer, _, err := search(t, native)
		c.Assert(err, qt.IsNil)
		c.Assert(resultText(t, answer), qt.Equals, text)
		c.Assert(fallback.Load(), qt.Equals, int32(0))
	}
	c.Assert(index.Release(), qt.IsNil)
	c.Assert(m.Drain(ctx, index.entry.spec.ShardKey, "evict-index"), qt.IsNil)
	_, err = owner.Observe(ctx)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(os.WriteFile(path, []byte("newer"), 0o600), qt.IsNil)
	answer, _, err := search(t, native)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "newer")
	c.Assert(fallback.Load() > 0, qt.IsTrue)
}

func TestKeeperNeverBorrowsAnOlderScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m, index, native := indexedAndNative(t)
		freezeNativeInventory(t, m, native)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		first := make(chan struct{})
		next := make(chan struct{})
		var calls atomic.Int32
		index.entry.indexedInventory.Close()
		index.entry.indexedInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
			got, err := watch.Scan(ctx, index.entry.watchOptions)
			if calls.Add(1) == 1 {
				close(first)
				select {
				case <-next:
				case <-ctx.Done():
					return watch.Snapshot{}, ctx.Err()
				}
			}
			return got, err
		})
		done := make(chan error, 1)
		go func() {
			_, err := index.entry.indexedInventory.Observe(ctx)
			done <- err
		}()
		select {
		case <-first:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		path := filepath.Join(native.entry.spec.Root, "data.txt")
		c.Assert(os.WriteFile(path, []byte("new"), 0o600), qt.IsNil)
		type observation struct {
			snapshot watch.Snapshot
			err      error
		}
		observe := func(ctx context.Context) <-chan observation {
			result := make(chan observation, 1)
			go func() {
				snapshot, err := m.scan(ctx, native.entry)
				result <- observation{snapshot, err}
			}()
			return result
		}
		canceled, stop := context.WithCancel(ctx)
		retiring := observe(canceled)
		current := observe(ctx)
		synctest.Wait()
		stop()
		synctest.Wait()
		c.Assert((<-retiring).err, qt.ErrorIs, context.Canceled)
		// A later caller waits for a new scan even when a peer is already
		// reading. Canceling one waiter does not abort the surviving one.
		select {
		case <-current:
			t.Fatal("keeper completed while the previous scan still owned the observation")
		default:
		}
		close(next)
		got := <-current
		c.Assert(got.err, qt.IsNil)
		c.Assert(<-done, qt.IsNil)
		c.Assert(calls.Load(), qt.Equals, int32(2))
		c.Assert(got.snapshot.Entries[path].Digest, qt.Equals, sha256.Sum256([]byte("new")))
		c.Assert(native.Release(), qt.IsNil)
		c.Assert(m.Drain(ctx, "keeper", "evict-native"), qt.IsNil)
		_, err := index.entry.indexedInventory.Observe(ctx)
		c.Assert(err, qt.IsNil)
	})
}

func TestKeeperRetainsItsOwnScope(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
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
	// A matching observer can also close between lookup and enrollment.
	index.entry.indexedInventory.Close()
	snapshot, err = m.scan(t.Context(), native.entry)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries[filepath.Join(wider.Root, "data.txt")].Digest, qt.Equals, sha256.Sum256([]byte("initial")))
}

func TestKeeperPropagatesAnIndexedProofError(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	index.entry.indexedInventory.Close()
	index.entry.indexedInventory = watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
		return watch.Snapshot{}, os.ErrPermission
	})
	_, err := m.scan(t.Context(), native.entry)
	c.Assert(err, qt.ErrorIs, os.ErrPermission)
}

func BenchmarkKeeperFirstObservation(b *testing.B) {
	root := b.TempDir()
	for i := range 4096 {
		file := filepath.Join(root, fmt.Sprintf("source_%04d.go", i))
		if err := os.WriteFile(file, []byte("package sample\n"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	opts, err := watch.Pin(watch.Options{Roots: []string{root}, MaxFiles: 5000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	if err != nil {
		b.Fatal(err)
	}
	indexed := &entry{spec: Spec{Key: "index", Indexed: true}, watchOptions: opts, ready: make(chan struct{})}
	indexed.indexedInventory = watch.NewCheckoutSnapshotObservation(opts, watch.Snapshot{}, nil)
	b.Cleanup(indexed.indexedInventory.Close)
	before, err := indexed.indexedInventory.Observe(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	close(indexed.ready)
	m := &Manager{entries: map[string]*entry{"index": indexed}}
	keeper := &entry{watchOptions: opts, inventory: before}
	b.ReportAllocs()
	for b.Loop() {
		keeper.nativeInventory = watch.NewSnapshotObservation(opts, before, nil)
		got, err := m.scan(b.Context(), keeper)
		keeper.nativeInventory.Close()
		if err != nil || got.Revision != before.Revision {
			b.Fatalf("keeper did not confirm the checkout: %v", err)
		}
	}
}

func TestKeeperRequiresReadyPinnedPeer(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	scope := watch.Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8}
	pinned, err := watch.Pin(scope)
	c.Assert(err, qt.IsNil)
	peer := &entry{spec: Spec{Key: "index", Indexed: true, ShardKey: "index"}, watchOptions: pinned, ready: make(chan struct{})}
	peer.indexedInventory = watch.NewCheckoutSnapshotObservation(pinned, watch.Snapshot{}, nil)
	t.Cleanup(peer.indexedInventory.Close)
	m := &Manager{entries: map[string]*entry{"index": peer}, draining: make(map[string]bool)}
	c.Assert(os.Rename(root, filepath.Join(parent, "old")), qt.IsNil)
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	replacement, err := watch.Pin(scope)
	c.Assert(err, qt.IsNil)
	m.mu.Lock()
	defer m.mu.Unlock()
	c.Assert(m.indexedPeerLocked(pinned), qt.IsNil)
	close(peer.ready)
	c.Assert(m.indexedPeerLocked(pinned), qt.Equals, peer.indexedInventory)
	c.Assert(m.indexedPeerLocked(replacement), qt.IsNil)
	m.draining["index"] = true
	c.Assert(m.indexedPeerLocked(pinned), qt.IsNil)
}
