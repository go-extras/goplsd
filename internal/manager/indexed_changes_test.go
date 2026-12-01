package manager

import (
	"context"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

type blockedHintSession struct{ Session }

func (blockedHintSession) ReconcileSnapshot(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), func(context.Context) error) error {
	panic("an unverified hint attempted to publish")
}

func TestCheckoutHintYieldsToForeground(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, nil)
	e := &entry{spec: Spec{Key: "work", ShardKey: "shared", Indexed: true}, ctx: t.Context(), session: blockedHintSession{}, ready: make(chan struct{}), op: make(chan struct{}, 1), leases: map[*Lease]struct{}{new(Lease): {}}}
	m.mu.Lock()
	m.entries[e.spec.Key] = e
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.entries, e.spec.Key); m.mu.Unlock() }()
	wake := checkoutWake{e.spec.Key, e.ready}
	started, canceled, unblock, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	go func() {
		defer close(done)
		m.refreshChangedCheckout(wake, func(ctx context.Context, _ *entry) (watch.Snapshot, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-unblock
			return watch.Snapshot{}, ctx.Err()
		})
	}()
	<-started
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	permit, err := m.admitLane(ctx, "foreground", 0, e)
	if err != nil {
		t.Fatalf("foreground waited for background I/O: %v", err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("foreground admission did not cancel the checkout scan")
	}
	permit.release()
	close(unblock)
	<-done
}

func TestCheckoutHintSkipsActiveDelivery(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, nil)
	e := &entry{spec: Spec{Key: "held", Indexed: true}, ctx: t.Context(), ready: make(chan struct{}), op: make(chan struct{}, 1), active: 1, session: blockedHintSession{}, leases: map[*Lease]struct{}{new(Lease): {}}}
	m.mu.Lock()
	m.entries[e.spec.Key] = e
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.entries, e.spec.Key); m.mu.Unlock() }()
	m.refreshChangedCheckout(checkoutWake{e.spec.Key, e.ready}, func(context.Context, *entry) (watch.Snapshot, error) {
		t.Fatal("hint entered a context during delivery")
		return watch.Snapshot{}, nil
	})
}
