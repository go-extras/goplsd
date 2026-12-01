package manager

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

type startupInventoryFactory struct {
	*fakeFactory
	inputs []watch.Snapshot
}

type directReconcileFactory struct {
	*fakeFactory
	externalStarted  chan struct{}
	externalCanceled chan struct{}
	startOnce        sync.Once
	cancelOnce       sync.Once
	reconciles       atomic.Int32
}

func (f *directReconcileFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	fake, ok := session.(*fakeSession)
	if !ok {
		return nil, errors.New("fake factory returned an unexpected session")
	}
	return &directReconcileSession{fakeSession: fake, factory: f, root: spec.Root}, nil
}

type directReconcileSession struct {
	*fakeSession
	factory *directReconcileFactory
	root    string
}

func (s *directReconcileSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	s.factory.startOnce.Do(func() { close(s.factory.externalStarted) })
	<-ctx.Done()
	s.factory.cancelOnce.Do(func() { close(s.factory.externalCanceled) })
	return false, ctx.Err()
}

func (s *directReconcileSession) ReconcileSnapshotSpeculative(ctx context.Context, generation uint64, _, _ watch.Snapshot,
	inspect func(context.Context, SnapshotLookup), validate func(context.Context) error,
) error {
	data, err := os.ReadFile(filepath.Join(s.root, "data.txt"))
	if err != nil {
		return err
	}
	if inspect != nil {
		inspect(ctx, func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return nativeResult(string(data)), nil
		})
	}
	if err := validate(ctx); err != nil {
		return err
	}
	s.loaded = string(data)
	s.identity.Generation = generation
	s.factory.reconciles.Add(1)
	return nil
}

func (f *startupInventoryFactory) OpenIndexed(ctx context.Context, spec Spec, generation uint64, inputs watch.Snapshot) (Session, error) {
	f.inputs = append(f.inputs, inputs)
	return f.Open(ctx, spec, generation, nil)
}

func TestIndexedLocalChangeCancelsUnfinishedExternalObservation(t *testing.T) {
	c := qt.New(t)
	f := &directReconcileFactory{fakeFactory: &fakeFactory{}, externalStarted: make(chan struct{}), externalCanceled: make(chan struct{})}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "indexed-local-change")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	before := lease.Metadata()
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer, latest, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(f.reconciles.Load(), qt.Equals, int32(1))
	select {
	case <-f.externalStarted:
	default:
		t.Fatal("external observation did not start beside the checkout scan")
	}
	select {
	case <-f.externalCanceled:
	default:
		t.Fatal("local change did not cancel the unfinished external observation")
	}
}

func TestIndexedStartupRejectsSameStatChangeAfterInventory(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-startup")
	spec.Indexed = true
	file := filepath.Join(spec.Root, "data.txt")
	info, err := os.Stat(file)
	c.Assert(err, qt.IsNil)
	f := &startupInventoryFactory{fakeFactory: &fakeFactory{
		onBarrier: func(context.Context, *fakeSession) error {
			if err := os.WriteFile(file, []byte("changed"), 0o600); err != nil {
				return err
			}
			return os.Chtimes(file, info.ModTime(), info.ModTime())
		},
	}}
	m := newTestManager(t, f, nil)
	lease := acquire(t, m, spec, "client")
	c.Assert(f.inputs, qt.HasLen, 2)
	c.Assert(f.inputs[0].Entries[file].Digest, qt.Equals, sha256.Sum256([]byte("initial")))
	c.Assert(f.inputs[1].Entries[file].Digest, qt.Equals, sha256.Sum256([]byte("changed")))
	stats := f.snapshot()
	c.Assert(stats.closes, qt.Equals, 1)
	c.Assert(lease.Metadata().Identity, qt.Equals, stats.sessions[1].identity)
}

func TestIndexedInitializeUsesPublishedCapabilitiesAndVerifiesFirstQuery(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-initialization")
	spec.Indexed = true
	f := &fakeFactory{onCall: func(_ context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		return nativeResult(s.loaded), nil
	}}
	m := newTestManager(t, f, nil)
	lease := acquire(t, m, spec, "client")
	initial := lease.Metadata()
	file := filepath.Join(spec.Root, "data.txt")
	info, err := os.Stat(file)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(file, []byte("changed"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(file, info.ModTime(), info.ModTime()), qt.IsNil)
	init, metadata, err := lease.InitializeResult(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(init, qt.IsNotNil)
	c.Assert(metadata.Identity, qt.Equals, initial.Identity)
	c.Assert(metadata.Fresh, qt.IsFalse)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	answer, latest, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Identity.Generation > initial.Identity.Generation, qt.IsTrue)
}

func TestConcurrentIndexedReadersRecheckGenerationAfterSave(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-concurrent")
	spec.Indexed = true
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	f := &fakeFactory{onCall: func(ctx context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nativeResult(s.loaded), nil
	}}
	m := newTestManager(t, f, nil)
	first, second := acquire(t, m, spec, "first"), acquire(t, m, spec, "second")
	before := first.Metadata()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	type outcome struct {
		result   *mcp.CallToolResult
		metadata Metadata
		err      error
	}
	request := &mcp.CallToolParams{Name: "goplsd_index_definition"}
	result := make(chan outcome, 1)
	go func() {
		answer, metadata, err := first.CallTool(ctx, request, 0)
		result <- outcome{answer, metadata, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the old reader did not start")
	}
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	answer, latest, err := second.CallTool(ctx, request, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(m.Status().Active, qt.Equals, 1) // The first reader remains charged.
	close(release)
	select {
	case late := <-result:
		c.Assert(late.err, qt.IsNil)
		c.Assert(resultText(t, late.result), qt.Equals, "changed")
		c.Assert(late.metadata.Identity, qt.Equals, latest.Identity)
	case <-ctx.Done():
		t.Fatal("the old reader did not finish its retry")
	}
	c.Assert(f.snapshot().opens, qt.Equals, 2)
	c.Assert(m.Status().Active, qt.Equals, 0)
}

func TestIndexedDeliveryRequiresOverlappingCheckoutAndExternalProofs(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	checkoutStarted, externalStarted := make(chan struct{}), make(chan struct{})
	checkoutDone, allowExternal := make(chan struct{}), make(chan struct{})
	verify := func(ctx context.Context) (bool, error) {
		close(externalStarted)
		select {
		case <-allowExternal:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	m := newTestManager(t, observedIndexFactory{fakeFactory: &fakeFactory{}, verify: verify}, nil)
	spec := fixture(t, "indexed-parallel-proof")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	snapshot := lease.entry.inventory
	lease.entry.indexedInventory.Close()
	lease.entry.indexedInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		close(checkoutStarted)
		select {
		case <-externalStarted:
			close(checkoutDone)
			return snapshot, nil
		case <-ctx.Done():
			return watch.Snapshot{}, ctx.Err()
		}
	})
	type outcome struct {
		result *mcp.CallToolResult
		err    error
	}
	answer := make(chan outcome, 1)
	go func() {
		result, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
		answer <- outcome{result, err}
	}()
	for _, step := range []<-chan struct{}{checkoutStarted, externalStarted, checkoutDone} {
		select {
		case <-step:
		case <-ctx.Done():
			t.Fatal("checkout and external verification did not overlap")
		}
	}
	select {
	case result := <-answer:
		t.Fatalf("result returned before dependency verification: %+v", result)
	default:
	}
	close(allowExternal)
	select {
	case result := <-answer:
		c.Assert(result.err, qt.IsNil)
		c.Assert(resultText(t, result.result), qt.Equals, "initial")
	case <-ctx.Done():
		t.Fatal("the verified result did not return")
	}
}

func TestIndexedExternalFailureCancelsCheckoutProof(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	checkoutStarted, checkoutStopped := make(chan struct{}), make(chan struct{})
	witnessErr := errors.New("external witness failed")
	verify := func(ctx context.Context) (bool, error) {
		select {
		case <-checkoutStarted:
			return false, witnessErr
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	m := newTestManager(t, observedIndexFactory{fakeFactory: &fakeFactory{}, verify: verify}, nil)
	spec := fixture(t, "indexed-proof-failure")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	lease.entry.indexedInventory.Close()
	lease.entry.indexedInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		close(checkoutStarted)
		<-ctx.Done()
		close(checkoutStopped)
		return watch.Snapshot{}, ctx.Err()
	})
	result, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.ErrorIs, witnessErr)
	c.Assert(result, qt.IsNil)
	c.Assert(lease.Metadata().Fresh, qt.IsFalse)
	select {
	case <-checkoutStopped:
	case <-ctx.Done():
		t.Fatal("checkout observation stayed live without a waiter")
	}
}

func TestPublishedSnapshotAvoidsBothInputObservations(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-published")
	spec.Indexed = true
	var scans atomic.Int32
	unavailable := errors.New("input observation unavailable")
	m := newTestManager(t, observedIndexFactory{fakeFactory: &fakeFactory{}, verify: func(context.Context) (bool, error) {
		scans.Add(1)
		return false, unavailable
	}}, nil)
	lease := acquire(t, m, spec, "reader")
	lease.entry.indexedInventory.Close()
	observeCheckout := func(context.Context) (watch.Snapshot, error) {
		scans.Add(1)
		return watch.Snapshot{}, unavailable
	}
	lease.entry.indexedInventory = watch.NewObservation(observeCheckout)
	snapshot := lease.Metadata().Snapshot
	c.Assert(snapshot, qt.Not(qt.Equals), "")

	params := &mcp.CallToolParams{Name: "goplsd_index_batch"}
	result, metadata, err := lease.CallSnapshotTool(t.Context(), params, 0, snapshot)
	c.Assert(err, qt.IsNil)
	c.Assert(result, qt.IsNotNil)
	c.Assert(metadata.Fresh, qt.IsFalse)
	c.Assert(metadata.Snapshot, qt.Equals, snapshot)
	_, release, err := lease.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.IsNil)
	release()
	c.Assert(scans.Load(), qt.Equals, int32(0))

	result, _, err = lease.CallTool(t.Context(), params, 0)
	c.Assert(err, qt.ErrorIs, unavailable)
	c.Assert(result, qt.IsNil)
	c.Assert(scans.Load() > 0, qt.IsTrue)
	// The failed current request may cancel its waiter before the shared
	// checkout worker exits. Join that work before measuring the stale request.
	lease.entry.indexedInventory.Close()
	lease.entry.indexedInventory = watch.NewObservation(observeCheckout)
	before := scans.Load()
	result, _, err = lease.CallSnapshotTool(t.Context(), params, 0, snapshot)
	lease.entry.indexedInventory.Close()
	c.Assert(result, qt.IsNil)
	typed, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(typed.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	c.Assert(scans.Load(), qt.Equals, before)
}

func TestRetiringIndexJoinsCanceledDetachedReader(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-retire")
	spec.Indexed = true
	started, interrupted, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	f := &fakeFactory{onCall: func(ctx context.Context, _ *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		close(started)
		<-ctx.Done()
		close(interrupted)
		<-unblock
		return nil, ctx.Err()
	}}
	m := newTestManager(t, f, nil)
	t.Cleanup(release)
	lease := acquire(t, m, spec, "reader")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer := make(chan error, 1)
	go func() {
		_, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
		answer <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("indexed read did not start")
	}
	removed := make(chan error, 1)
	go func() { removed <- m.Remove(ctx, spec.Key) }()
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("removing the context did not cancel its reader")
	}
	c.Assert(m.Status().Closing, qt.Equals, 1)
	c.Assert(f.snapshot().closes, qt.Equals, 0)
	release()
	select {
	case err := <-answer:
		c.Assert(err, qt.IsNotNil)
	case <-ctx.Done():
		t.Fatal("reader did not finish")
	}
	select {
	case err := <-removed:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		t.Fatal("retirement did not join the reader")
	}
	c.Assert(f.snapshot().closes, qt.Equals, 1)
	c.Assert(m.Status().Closing, qt.Equals, 0)
}

func TestIndexedReadRegistrationIsBoundToLeaseAndGeneration(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{}, nil)
	spec := fixture(t, "indexed-registration")
	spec.Indexed = true
	first := acquire(t, m, spec, "first")
	second := acquire(t, m, spec, "second")
	metadata := first.Metadata()
	registration := first.RegisterIndexedRead(metadata.Sequence)
	c.Assert(registration.forRequest(first, metadata).IsZero(), qt.IsFalse)
	c.Check(registration.forRequest(second, metadata).IsZero(), qt.IsTrue)
	c.Check(first.RegisterIndexedRead(metadata.Sequence+1).at.IsZero(), qt.IsTrue)
	changed := metadata
	changed.Sequence++
	c.Check(registration.forRequest(first, changed).IsZero(), qt.IsTrue)
	changed = metadata
	changed.Identity.Generation++
	c.Check(registration.forRequest(first, changed).IsZero(), qt.IsTrue)
}
