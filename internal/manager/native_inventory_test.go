package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestNativeInventoryObservationRoutesScansAndCloses(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, nil)
	lease := acquire(t, m, fixture(t, "native-inventory"), "client")
	e := lease.entry
	if e.nativeInventory == nil {
		t.Fatal("native context has no retained inventory observation")
	}

	e.nativeInventory.Close()
	want := watch.Snapshot{Revision: "retained-native-inventory"}
	observation := watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
		return want, nil
	})
	e.nativeInventory = observation
	got, err := m.scan(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != want.Revision {
		t.Fatalf("scan revision = %q, want %q", got.Revision, want.Revision)
	}

	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(t.Context(), e.spec.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := observation.Observe(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("retired observation returned %v, want context cancellation", err)
	}
}

func TestNativeRefreshUsesRetainedObservationForSubscriptionFence(t *testing.T) {
	m := newTestManager(t, &fakeFactory{register: true}, nil)
	lease := acquire(t, m, fixture(t, "native-subscription-inventory"), "client")
	e := lease.entry
	e.nativeInventory.Close()
	var scans atomic.Int32
	m.mu.Lock()
	snapshot := e.inventory
	m.mu.Unlock()
	e.nativeInventory = watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
		scans.Add(1)
		return snapshot, nil
	})

	if err := m.refresh(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("inventory observations = %d, want admission and subscription fences", got)
	}
}

type inventoryTestSession struct {
	Session
	checkoutOnly bool
	checks       atomic.Int32
}

func (s *inventoryTestSession) CheckoutOnly() bool { return s.checkoutOnly }

func (s *inventoryTestSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	s.checks.Add(1)
	return ctx.Err() == nil, ctx.Err()
}

func TestNativeAdmissionSharesOnlyCheckoutObservations(t *testing.T) {
	for _, tt := range []struct {
		name  string
		local bool
		scans int32
	}{
		{"checkout", true, 2},
		{"external", false, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := qt.New(t)
			m := newTestManager(t, &fakeFactory{register: true}, nil)
			lease := acquire(t, m, fixture(t, "native-preflight"), "client")
			e := lease.entry
			e.nativeInventory.Close()
			var scans atomic.Int32
			m.mu.Lock()
			s := &inventoryTestSession{Session: e.session, checkoutOnly: tt.local}
			e.session = s
			inputs := e.inventory
			e.nativeInventory = watch.NewObservation(func(context.Context) (watch.Snapshot, error) {
				scans.Add(1)
				return inputs, nil
			})
			m.mu.Unlock()
			_, _, err := search(t, lease)
			c.Assert(err, qt.IsNil)
			// Both routes still validate after the native result.
			c.Assert(scans.Load(), qt.Equals, tt.scans)
			c.Assert(s.checks.Load(), qt.Equals, int32(2))
		})
	}
}

func TestNativeSweepSharesObservationUntilDelivery(t *testing.T) {
	m := newTestManager(t, &fakeFactory{register: true}, nil)
	lease := acquire(t, m, fixture(t, "native-sweep"), "client")
	e := lease.entry
	e.nativeInventory.Close()
	var scans atomic.Int32
	e.nativeInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		scans.Add(1)
		return watch.Scan(ctx, e.watchOptions)
	})
	m.sweep()
	if got := scans.Load(); got != 1 {
		t.Fatalf("idle sweep made %d observations, want one", got)
	}
	if err := os.WriteFile(filepath.Join(e.spec.Root, "new.go"), []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.sweep()
	if got := scans.Load(); got != 3 {
		t.Fatalf("after a notification got %d observations, want three including the delivery fence", got)
	}
	m.sweep()
	if got := scans.Load(); got != 3 {
		t.Fatalf("a sweep of a changed context brought the total to %d, want three", got)
	}
	// The next request looks itself. After it, the sweeps go on.
	if _, _, err := search(t, lease); err != nil {
		t.Fatal(err)
	}
	e.nativeInventory.Close()
	e.nativeInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		scans.Add(1)
		return watch.Scan(ctx, e.watchOptions)
	})
	before := scans.Load()
	m.sweep()
	if got := scans.Load() - before; got != 1 {
		t.Fatalf("a sweep after a request made %d observations, want one", got)
	}
}

func TestAnUnusedContextIsObservedLessOften(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, &fakeFactory{register: true}, func(o *Options) { o.PollInterval = time.Second })
		lease := acquire(t, m, fixture(t, "native-idle"), "client")
		e := lease.entry
		var scans atomic.Int32
		m.mu.Lock()
		e.nativeInventory.Close()
		e.nativeInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
			scans.Add(1)
			return watch.Scan(ctx, e.watchOptions)
		})
		m.mu.Unlock()
		during := func(d time.Duration) int32 {
			before := scans.Load()
			time.Sleep(d)
			synctest.Wait()
			return scans.Load() - before
		}
		c.Assert(during(10*time.Second), qt.Equals, int32(10))
		during(290 * time.Second)
		c.Assert(during(300*time.Second), qt.Equals, int32(10))

		// The first request sees a file that no background observation has seen.
		c.Assert(os.WriteFile(filepath.Join(e.spec.Root, "new.go"), []byte("package p\n"), 0o600), qt.IsNil)
		before := lease.Metadata().Sequence
		_, _, err := search(t, lease)
		c.Assert(err, qt.IsNil)
		c.Assert(lease.Metadata().Sequence, qt.Equals, before+1)
		c.Assert(during(10*time.Second), qt.Equals, int32(10))
	})
}

func TestIndexedContextDoesNotCreateNativeInventoryObservation(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, nil)
	spec := fixture(t, "indexed-inventory")
	spec.Indexed = true
	lease := acquire(t, m, spec, "client")
	if lease.entry.nativeInventory != nil {
		t.Fatal("indexed context created a native inventory observation")
	}
	if lease.entry.indexedInventory == nil {
		t.Fatal("indexed context has no indexed inventory observation")
	}
}
