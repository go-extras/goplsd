package manager

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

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
