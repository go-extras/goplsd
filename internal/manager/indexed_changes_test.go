package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

type blockedHintSession struct{ Session }

func (blockedHintSession) ReconcileSnapshot(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), watch.SnapshotValidation) error {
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

// Drive a verified checkout hint directly, without depending on OS event delivery.
func TestCheckoutHintPublicationHasItsOwnDeadline(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, func(options *Options) {
		options.RequestTimeout = time.Second
		options.InitializationTimeout = 5 * time.Second
		options.PollInterval = time.Hour
	})
	spec := fixture(t, "checkout-hint-deadline")
	lease := acquire(t, m, spec, "client")
	before := lease.Metadata()
	e := lease.entry
	m.mu.Lock()
	fake, ok := e.session.(*fakeSession)
	if !ok {
		m.mu.Unlock()
		t.Fatal("fixture did not open its fake session")
	}
	session := &deadlineHintSession{fakeSession: fake}
	e.session = session
	m.mu.Unlock()

	if err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("new generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.refreshChangedCheckout(checkoutWake{spec.Key, e.ready}, m.scan)
	if session.remaining <= m.options.RequestTimeout || session.remaining > m.options.InitializationTimeout {
		t.Fatalf("publication budget = %s, want a separate initialization deadline", session.remaining)
	}
	if after := lease.Metadata(); !after.Fresh || after.Identity.Generation <= before.Identity.Generation {
		t.Fatalf("checkout hint did not publish a successor: before %+v, after %+v", before, after)
	}
}

func TestSuccessorPublicationBarrierHoldsValidatedGeneration(t *testing.T) {
	barrier := t.TempDir()
	t.Setenv(successorPublicationBarrier, barrier)
	m := newTestManager(t, &fakeFactory{}, func(options *Options) {
		options.InitializationTimeout = 5 * time.Second
		options.PollInterval = time.Hour
	})
	spec := fixture(t, "successor-publication-barrier")
	lease := acquire(t, m, spec, "client")
	before := lease.Metadata()
	e := lease.entry
	m.mu.Lock()
	fake, ok := e.session.(*fakeSession)
	if !ok {
		m.mu.Unlock()
		t.Fatal("fixture did not open its fake session")
	}
	e.session = &deadlineHintSession{fakeSession: fake}
	m.mu.Unlock()
	if err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("new generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.refreshChangedCheckout(checkoutWake{spec.Key, e.ready}, m.scan)
	}()
	release := func() {
		if err := os.WriteFile(filepath.Join(barrier, "release"), nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	defer release()
	deadline := time.After(4 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(barrier, "reached")); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatal("successor returned before the publication barrier")
		case <-deadline:
			t.Fatal("successor never reached the publication barrier")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if held := lease.Metadata(); held.Identity != before.Identity || held.Fresh {
		t.Fatalf("successor was published while held: before %+v, held %+v", before, held)
	}
	release()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("successor did not finish after release")
	}
	if after := lease.Metadata(); !after.Fresh || after.Identity.Generation <= before.Identity.Generation {
		t.Fatalf("successor was not published after release: before %+v, after %+v", before, after)
	}
}

func TestSuccessorPublicationBarrierOutlivesOperationDeadline(t *testing.T) {
	barrier := t.TempDir()
	t.Setenv(successorPublicationBarrier, barrier)
	m := newTestManager(t, &fakeFactory{}, nil)
	spec := fixture(t, "successor-publication-deadline")
	lease := acquire(t, m, spec, "client")
	e := lease.entry
	before := lease.Metadata()
	m.mu.Lock()
	fake, ok := e.session.(*fakeSession)
	if !ok {
		m.mu.Unlock()
		t.Fatal("fixture did not open its fake session")
	}
	session := &deadlineHintSession{fakeSession: fake}
	e.session = session
	m.mu.Unlock()
	if err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("new generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := watch.ScanReuse(t.Context(), e.watchOptions, e.inventory)
	if err != nil {
		t.Fatal(err)
	}
	operation, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- m.reconcileSnapshot(operation, e, session, session.ReconcileSnapshot, next, nil, false)
	}()
	release := func() {
		if err := os.WriteFile(filepath.Join(barrier, "release"), nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	defer release()
	reached := filepath.Join(barrier, "reached")
	deadline := time.After(4 * time.Second)
	for {
		if _, err := os.Stat(reached); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("successor returned before the publication barrier: %v", err)
		case <-deadline:
			t.Fatal("successor never reached the publication barrier")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("operation cancellation released the publication barrier: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if held := lease.Metadata(); held.Identity != before.Identity {
		t.Fatalf("successor was published after its operation deadline: before %+v, held %+v", before, held)
	}
	release()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("released successor returned %v, want the canceled operation", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("successor did not finish after release")
	}
	if after := lease.Metadata(); after.Identity != before.Identity {
		t.Fatalf("canceled successor was published: before %+v, after %+v", before, after)
	}
}

// A foreground deadline leaves a verified source change for the idle worker.
func TestTimedOutIndexedReconcileLeavesCheckoutHintPending(t *testing.T) {
	m := newTestManager(t, &fakeFactory{}, func(options *Options) { options.PollInterval = time.Hour })
	spec := fixture(t, "expired-indexed-reconcile")
	lease := acquire(t, m, spec, "client")
	if err := os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("new generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := lease.Metadata()
	next, err := m.scan(t.Context(), lease.entry)
	if err != nil {
		t.Fatal(err)
	}
	rejected := indexedRetry{changed: next, reconcile: func(ctx context.Context, _ uint64, _, _ watch.Snapshot, _ func(context.Context, SnapshotLookup), _ watch.SnapshotValidation) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _, err = lease.retryIndexed(ctx, before, rejected, &indexedReplay{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retry returned %v, want the original deadline", err)
	}
	m.mu.Lock()
	pending := lease.entry.hintPending
	m.mu.Unlock()
	if !pending || lease.Metadata().Fresh {
		t.Fatal("timed-out edit must remain pending and its old generation must not be fresh")
	}
}

type deadlineHintSession struct {
	*fakeSession
	remaining time.Duration
}

func (s *deadlineHintSession) ReconcileSnapshot(ctx context.Context, generation uint64, _, _ watch.Snapshot, _ func(context.Context, SnapshotLookup), validate watch.SnapshotValidation) error {
	if deadline, ok := ctx.Deadline(); ok {
		s.remaining = time.Until(deadline)
	}
	if err := validate(ctx, nil); err != nil {
		return err
	}
	s.identity.Generation = generation
	return nil
}
