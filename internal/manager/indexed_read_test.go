package manager

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
	inspect func(context.Context, SnapshotLookup), validate watch.SnapshotValidation,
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
	if err := validate(ctx, nil); err != nil {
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

func TestIndexedLocalChangeReconcilesWithoutExternalObservation(t *testing.T) {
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
		t.Fatal("warm request polled pinned dependencies")
	default:
	}
	select {
	case <-f.externalCanceled:
		t.Fatal("unused external observation was canceled")
	default:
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
	c.Assert(m.Status().Active, qt.Equals, 0)
	c.Assert(m.Status().Pending, qt.Equals, 1) // The first reader retains its bounded pending charge.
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

func TestIndexedDeliveryRequiresCheckoutProofOnly(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	checkoutStarted, allowCheckout := make(chan struct{}), make(chan struct{})
	var externalCalls atomic.Int32
	verify := func(context.Context) (bool, error) {
		externalCalls.Add(1)
		return false, errors.New("pinned dependency observation must not run")
	}
	m := newTestManager(t, observedIndexFactory{fakeFactory: &fakeFactory{}, verify: verify}, nil)
	spec := fixture(t, "indexed-checkout-proof")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	snapshot := lease.entry.inventory
	lease.entry.indexedInventory.Close()
	lease.entry.indexedInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		close(checkoutStarted)
		select {
		case <-allowCheckout:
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
	select {
	case <-checkoutStarted:
	case <-ctx.Done():
		t.Fatal("checkout verification did not start")
	}
	select {
	case result := <-answer:
		t.Fatalf("result returned before checkout verification: %+v", result)
	default:
	}
	c.Assert(externalCalls.Load(), qt.Equals, int32(0))
	close(allowCheckout)
	select {
	case result := <-answer:
		c.Assert(result.err, qt.IsNil)
		c.Assert(resultText(t, result.result), qt.Equals, "initial")
	case <-ctx.Done():
		t.Fatal("the verified result did not return")
	}
	c.Assert(externalCalls.Load(), qt.Equals, int32(0))
}

func TestIndexedProofDoesNotOccupyExecutionSlot(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	lookedUp := make(chan struct{}, 3)
	f := &fakeFactory{onCall: func(_ context.Context, session *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		lookedUp <- struct{}{}
		return nativeResult(session.loaded), nil
	}}
	m := newTestManager(t, f, func(options *Options) {
		options.MaxConcurrent = 1
		options.MaxPending = 3
		options.MaxPendingPerClient = 3
	})
	spec := fixture(t, "indexed-proof-execution")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	snapshot := lease.entry.inventory
	lease.entry.indexedInventory.Close()
	proofStarted, releaseProof := make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	lease.entry.indexedInventory = watch.NewObservation(func(ctx context.Context) (watch.Snapshot, error) {
		if scans.Add(1) == 1 {
			close(proofStarted)
			select {
			case <-releaseProof:
			case <-ctx.Done():
				return watch.Snapshot{}, ctx.Err()
			}
		}
		return snapshot, nil
	})

	type outcome struct {
		result *mcp.CallToolResult
		err    error
	}
	answers := make(chan outcome, 3)
	call := func() {
		result, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
		answers <- outcome{result: result, err: err}
	}
	go call()
	select {
	case <-proofStarted:
	case <-ctx.Done():
		t.Fatal("first checkout proof did not start")
	}
	go call()
	go call()
	for range 3 {
		select {
		case <-lookedUp:
		case <-ctx.Done():
			t.Fatal("queued indexed lookup did not pass the occupied proof", ctx.Err())
		}
	}
	close(releaseProof)
	for range 3 {
		select {
		case answer := <-answers:
			c.Assert(answer.err, qt.IsNil)
			c.Assert(resultText(t, answer.result), qt.Equals, "initial")
		case <-ctx.Done():
			t.Fatal("indexed lookup did not complete", ctx.Err())
		}
	}
	c.Assert(m.Status().Active, qt.Equals, 0)
	c.Assert(m.Status().Pending, qt.Equals, 0)
}

func TestQueuedIndexedLookupsShareOneCheckoutProof(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstStarted, releaseFirst := make(chan struct{}), make(chan struct{})
	secondStarted, releaseSecond := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	f := &fakeFactory{onCall: func(ctx context.Context, session *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case 2:
			close(secondStarted)
			select {
			case <-releaseSecond:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return nativeResult(session.loaded), nil
	}}
	m := newTestManager(t, f, func(options *Options) {
		options.MaxConcurrent = 1
		options.MaxPending = 3
		options.MaxPendingPerClient = 3
	})
	spec := fixture(t, "indexed-proof-cohort")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	snapshot := lease.entry.inventory
	lease.entry.indexedInventory.Close()
	var scans atomic.Int32
	lease.entry.indexedInventory = watch.NewCheckoutSnapshotObservation(
		lease.entry.watchOptions, snapshot, func(watch.Snapshot) { scans.Add(1) },
	)
	type outcome struct {
		result *mcp.CallToolResult
		err    error
	}
	answers := make(chan outcome, 3)
	call := func() {
		result, _, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
		answers <- outcome{result: result, err: err}
	}
	go call()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("first lookup did not start")
	}
	go call()
	go call()
	select {
	case <-secondStarted:
	case <-ctx.Done():
		t.Fatal("second immutable lookup occupied the native-work execution slot")
	}
	for m.Status().Pending != 3 {
		if err := ctx.Err(); err != nil {
			c.Assert(err, qt.IsNil, qt.Commentf("lookup cohort did not enter admission"))
		}
		runtime.Gosched()
	}
	close(releaseFirst)
	for m.Status().IndexedCohortWaits == 0 {
		c.Assert(ctx.Err(), qt.IsNil, qt.Commentf("first lookup did not enroll in the observation"))
		runtime.Gosched()
	}
	c.Assert(scans.Load(), qt.Equals, int32(0))
	close(releaseSecond)
	for range 3 {
		select {
		case answer := <-answers:
			c.Assert(answer.err, qt.IsNil)
			c.Assert(resultText(t, answer.result), qt.Equals, "initial")
		case <-ctx.Done():
			t.Fatal("indexed proof cohort did not complete", ctx.Err())
		}
	}
	c.Assert(scans.Load(), qt.Equals, int32(1))
	c.Assert(m.Status().IndexedProofAttempts, qt.Equals, uint64(3))
	c.Assert(m.Status().Contexts[0].IndexedProofAttempts, qt.Equals, uint64(3))
	c.Assert(m.Status().Active, qt.Equals, 0)
	c.Assert(m.Status().Pending, qt.Equals, 0)
}

func TestIndexedPinnedDependencyFailureIsNotPolled(t *testing.T) {
	c := qt.New(t)
	witnessErr := errors.New("external witness failed")
	var calls atomic.Int32
	verify := func(context.Context) (bool, error) {
		calls.Add(1)
		return false, witnessErr
	}
	m := newTestManager(t, observedIndexFactory{fakeFactory: &fakeFactory{}, verify: verify}, nil)
	spec := fixture(t, "indexed-pinned-dependency")
	spec.Indexed = true
	lease := acquire(t, m, spec, "reader")
	result, metadata, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "initial")
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(calls.Load(), qt.Equals, int32(0))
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
	observe := func(context.Context) (watch.Snapshot, error) {
		scans.Add(1)
		return watch.Snapshot{}, unavailable
	}
	lease.entry.indexedInventory = watch.NewObservation(observe)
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
	// Join the previous request, then keep both inputs observable for the stale read.
	lease.entry.indexedInventory.Close()
	lease.entry.indexedInventory = watch.NewObservation(observe)
	before := scans.Load()
	result, _, err = lease.CallSnapshotTool(t.Context(), params, 0, snapshot)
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
