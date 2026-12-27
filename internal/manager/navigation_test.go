package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/watch"
)

type navigationFactory struct {
	*fakeFactory
	navigate func(context.Context, keeper.Navigation) ([]keeper.Location, error)
}

func (f navigationFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	return navigationSession{Session: session, navigate: f.navigate}, nil
}

type navigationSession struct {
	Session
	navigate func(context.Context, keeper.Navigation) ([]keeper.Location, error)
}

func (s navigationSession) Navigate(ctx context.Context, query keeper.Navigation) ([]keeper.Location, error) {
	return s.navigate(ctx, query)
}

func TestNavigateSavedRefusesConcurrentSaveAndDoesNotConnectMCP(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-navigate")
	path := filepath.Join(spec.Root, "source.go")
	c.Assert(os.WriteFile(path, []byte("package fixture\nvar Origin int\n"), 0o600), qt.IsNil)
	factory := navigationFactory{fakeFactory: &fakeFactory{}, navigate: func(_ context.Context, query keeper.Navigation) ([]keeper.Location, error) {
		if err := os.WriteFile(path, []byte("package fixture\nvar WrittenWhileReading int\n"), 0o600); err != nil {
			return nil, err
		}
		return []keeper.Location{{URI: query.URI, Range: keeper.Range{Start: query.Position, End: query.Position}}}, nil
	}}
	m := newTestManager(t, factory, nil)
	lease := acquire(t, m, spec, "navigator")
	locations, _, err := lease.NavigateSaved(t.Context(), SavedNavigation{
		URI: watch.PathURI(path), ByteOffset: len("package fixture\nvar "),
	}, 0)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)
	c.Assert(locations, qt.IsNil)
	c.Assert(factory.snapshot().connects, qt.Equals, 0)
}

func TestClosingContextDuringStartupRejectsItsWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		started := make(chan struct{})
		factory := &fakeFactory{onOpen: func(ctx context.Context) error {
			select {
			case <-started:
				return nil // Only a new acquisition may get here.
			default:
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
		}}
		m := newTestManager(t, factory, nil)
		spec := unwatchedFixture(t, "closed-during-load")
		ctx := t.Context()
		wait := func(acquire func(context.Context, Spec, string, int64) (*Lease, error), client string) <-chan error {
			result := make(chan error, 1)
			go func() {
				lease, err := acquire(ctx, spec, client, 0)
				if lease != nil {
					err = errors.Join(err, lease.Release())
				}
				result <- err
			}()
			return result
		}
		request := wait(m.AcquireForRequest, "hybrid")
		<-started
		attach := wait(m.AcquireInitialization, "second")
		synctest.Wait()
		c.Assert(m.Remove(ctx, spec.Key), qt.IsNil)
		code(t, <-request, contract.CodeStaleGeneration)
		code(t, <-attach, contract.CodeStaleGeneration)
		c.Assert(factory.snapshot().opens, qt.Equals, 1)

		lease, err := m.AcquireForRequest(ctx, spec, "fresh", 0)
		c.Assert(err, qt.IsNil)
		c.Assert(lease.Release(), qt.IsNil)
		c.Assert(factory.snapshot().opens, qt.Equals, 2)
	})
}

func TestAcquireForRequestCancelsAbandonedStartup(t *testing.T) {
	c := qt.New(t)
	started, stopped := make(chan struct{}), make(chan error, 1)
	factory := &fakeFactory{onOpen: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	}}
	m := newTestManager(t, factory, nil)
	spec := fixture(t, "abandoned-native-startup")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		lease, err := m.AcquireForRequest(ctx, spec, "borrower", 0)
		if lease != nil {
			err = errors.Join(err, lease.Release())
		}
		result <- err
	}()
	<-started
	cancel()
	c.Assert(<-result, qt.ErrorIs, context.Canceled)
	c.Assert(<-stopped, qt.ErrorIs, context.Canceled)
}

func TestAcquireForRequestRetriesAfterAbandonedStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		started, abandoned, finishCleanup := make(chan struct{}), make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(finishCleanup) })
		defer finish()
		factory := &fakeFactory{onOpen: func(ctx context.Context) error {
			select {
			case <-started:
				return nil
			default:
				close(started)
			}
			<-ctx.Done()
			close(abandoned)
			<-finishCleanup
			return ctx.Err()
		}}
		m := newTestManager(t, factory, nil)
		spec := unwatchedFixture(t, "retry-abandoned-startup")
		firstCtx, cancelFirst := context.WithCancel(ctx)
		defer cancelFirst()
		borrow := func(ctx context.Context, id string) <-chan error {
			result := make(chan error, 1)
			go func() {
				lease, err := m.AcquireForRequest(ctx, spec, id, 0)
				if lease != nil {
					err = errors.Join(err, lease.Release())
				}
				result <- err
			}()
			return result
		}
		first := borrow(firstCtx, "previous")
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("first startup did not reach the backend")
		}
		cancelFirst()
		select {
		case <-abandoned:
		case <-ctx.Done():
			t.Fatal("backend did not observe startup cancellation")
		}
		c.Assert(<-first, qt.ErrorIs, context.Canceled)
		second := borrow(ctx, "replacement")
		// With admission available, the replacement can only block waiting for
		// startup. Keep cleanup blocked until it reaches that wait.
		synctest.Wait()
		select {
		case err := <-second:
			t.Fatalf("replacement returned before startup cleanup: %v", err)
		default:
		}
		c.Assert(factory.snapshot().opens, qt.Equals, 1)
		finish()
		c.Assert(<-second, qt.IsNil)
		c.Assert(factory.snapshot().opens, qt.Equals, 2)
	})
}

func TestNavigateSavedPreservesBackendFailureAndCancellation(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "native-navigation-errors")
	path := filepath.Join(spec.Root, "source.go")
	c.Assert(os.WriteFile(path, []byte("package fixture\nvar Origin int\n"), 0o600), qt.IsNil)
	backendFailure := errors.New("native LSP disconnected")
	started := make(chan struct{})
	calls := 0
	factory := navigationFactory{fakeFactory: &fakeFactory{}, navigate: func(ctx context.Context, _ keeper.Navigation) ([]keeper.Location, error) {
		calls++
		if calls == 1 {
			return nil, backendFailure
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	m := newTestManager(t, factory, nil)
	lease := acquire(t, m, spec, "navigator")
	query := SavedNavigation{URI: watch.PathURI(path), ByteOffset: len("package fixture\nvar ")}
	locations, _, err := lease.NavigateSaved(t.Context(), query, 0)
	c.Assert(locations, qt.IsNil)
	problem, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(problem.Data().Code, qt.Equals, contract.CodeBackendFailure)
	c.Assert(err, qt.ErrorIs, backendFailure)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := lease.NavigateSaved(ctx, query, 0)
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("cancellation probe did not reach native LSP: %v", err)
	}
	cancel()
	err = <-result
	problem, ok = errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(problem.Data().Code, qt.Equals, contract.CodeCancelled)
	c.Assert(calls, qt.Equals, 2)
	c.Assert(factory.snapshot().connects, qt.Equals, 0)
}

// A load that no client asked for costs no other context its place.
func TestAcquireAheadLeavesOthersAlone(t *testing.T) {
	c := qt.New(t)
	factory := &fakeFactory{}
	m := newTestManager(t, factory, func(o *Options) { o.MaxContexts = 2 })
	a, b := fixture(t, "a"), fixture(t, "b")
	for _, spec := range []Spec{a, b} {
		lease, err := m.AcquireAhead(t.Context(), spec, "ahead", 1)
		c.Assert(err, qt.IsNil)
		c.Assert(lease.Release(), qt.IsNil)
	}
	_, err := m.AcquireAhead(t.Context(), fixture(t, "d"), "ahead", 1)
	code(t, err, contract.CodeOverloaded)
	// The context that is there needs no room.
	lease, err := m.AcquireAhead(t.Context(), a, "ahead", 1)
	c.Assert(err, qt.IsNil)
	c.Assert(lease.Release(), qt.IsNil)
	c.Assert(factory.snapshot().opens, qt.Equals, 2)
	c.Assert(factory.snapshot().closes, qt.Equals, 0)
	c.Assert(acquire(t, m, fixture(t, "e"), "client").Release(), qt.IsNil)
	c.Assert(factory.snapshot().closes, qt.Equals, 1)
}

func TestLoadAheadLeavesAFailedContextToItsClients(t *testing.T) {
	c := qt.New(t)
	factory := &fakeFactory{register: true, onCall: func(_ context.Context, s *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		if s.loaded == "initial" {
			s.crash()
		}
		return nativeResult(s.loaded), nil
	}}
	m := newTestManager(t, factory, nil)
	spec := fixture(t, "failed")
	lease := acquire(t, m, spec, "client")
	_, _, err := search(t, lease)
	c.Assert(err, qt.IsNotNil)
	c.Assert(m.Status().Contexts[0].State, qt.Equals, "failed")

	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("repaired"), 0o600), qt.IsNil)
	_, err = m.AcquireAhead(t.Context(), spec, "ahead", 1)
	code(t, err, contract.CodeBackendFailure)
	c.Assert(factory.snapshot().opens, qt.Equals, 1)
	c.Assert(m.Status().Contexts[0].Clients, qt.Equals, 1)
	result, _, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "repaired")
}

// A build can need time to end after its removal.
func TestRemovedLoadAheadKeepsItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		started, finish := make(chan struct{}), make(chan struct{})
		m := newTestManager(t, &fakeFactory{onOpen: func(ctx context.Context) error {
			close(started)
			<-finish
			return ctx.Err()
		}}, nil)
		spec := unwatchedFixture(t, "removed")
		left := make(chan error, 1)
		go func() {
			_, err := m.AcquireAhead(t.Context(), spec, "ahead", 1)
			left <- err
		}()
		<-started
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		code(t, m.Remove(ctx, spec.Key), contract.CodeTimeout)
		_, err := m.AcquireAhead(t.Context(), unwatchedFixture(t, "other"), "ahead", 1)
		code(t, err, contract.CodeOverloaded)
		close(finish)
		c.Assert(<-left, qt.IsNotNil)
	})
}

// A connection for one question lists the tools first. This must not cost another
// look at all files.
func TestCatalogLooksAtNoFiles(t *testing.T) {
	c := qt.New(t)
	factory := &fakeFactory{register: true}
	m := newTestManager(t, factory, nil)
	spec := fixture(t, "one")
	lease, err := m.Acquire(t.Context(), spec, "client", 0)
	c.Assert(err, qt.IsNil)
	initial := lease.Metadata()
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600), qt.IsNil)
	tools, metadata, err := lease.Catalog(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(tools, qt.HasLen, 1)
	c.Assert(metadata.Identity, qt.Equals, initial.Identity)
	c.Assert(metadata.Fresh, qt.IsFalse)
	c.Assert(factory.snapshot().opens, qt.Equals, 1)

	// The question itself does look.
	result, after, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "updated")
	c.Assert(after.Identity.Generation > initial.Identity.Generation, qt.IsTrue)

	c.Assert(lease.Release(), qt.IsNil)
	_, _, err = lease.Catalog(t.Context())
	code(t, err, contract.CodeStaleGeneration)
}

// A connection attaches again if its lease is stale, but not if a request was
// canceled. The end of the lease must not look like the latter.
func TestRequestAfterTheLeaseIsStale(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{register: true}, nil)
	lease, err := m.Acquire(t.Context(), fixture(t, "one"), "client", 0)
	c.Assert(err, qt.IsNil)
	c.Assert(lease.Release(), qt.IsNil)
	for range 1000 { // The wrong answer needed a certain order of goroutines.
		_, _, err = lease.Catalog(t.Context())
		code(t, err, contract.CodeStaleGeneration)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = lease.Catalog(canceled)
	code(t, err, contract.CodeCancelled)
}

// The same applies to a request that waits for its turn.
func TestWaitingRequestWhileTheLeaseEnds(t *testing.T) {
	for _, test := range []struct {
		name string
		end  func(lease *Lease, cancel context.CancelFunc) error
		want contract.Code
	}{
		{name: "lease", end: func(lease *Lease, _ context.CancelFunc) error { return lease.Release() }, want: contract.CodeStaleGeneration},
		{name: "request", end: func(_ *Lease, cancel context.CancelFunc) error { cancel(); return nil }, want: contract.CodeCancelled},
		{name: "both", end: func(lease *Lease, cancel context.CancelFunc) error { cancel(); return lease.Release() }, want: contract.CodeCancelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			m := newTestManager(t, &fakeFactory{register: true}, nil)
			lease, err := m.Acquire(t.Context(), fixture(t, "one"), "client", 0)
			c.Assert(err, qt.IsNil)
			running, err := m.admitLane(t.Context(), "other", 0, lease.entry)
			c.Assert(err, qt.IsNil)
			defer running.release()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, _, err := lease.Catalog(ctx)
				result <- err
			}()
			waiting := func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return m.clientPending["client"] == 1
			}
			for !waiting() {
				time.Sleep(time.Millisecond)
			}
			c.Assert(test.end(lease, cancel), qt.IsNil)
			code(t, <-result, test.want)
		})
	}
}

func TestCatalogChecksItsAnswer(t *testing.T) {
	c := qt.New(t)
	factory := &fakeFactory{onList: func(s *fakeSession) { s.crash() }}
	lease := acquire(t, newTestManager(t, factory, nil), fixture(t, "crash"), "client")
	_, _, err := lease.Catalog(t.Context())
	code(t, err, contract.CodeBackendFailure)

	small := newTestManager(t, &fakeFactory{}, func(o *Options) { o.MaxResultBytes = 8 })
	_, _, err = acquire(t, small, fixture(t, "small"), "client").Catalog(t.Context())
	code(t, err, contract.CodeResourceExhausted)
	c.Assert(factory.snapshot().opens, qt.Equals, 1)
}

// A separate gopls process ends if a file changes. This must not happen while
// it still answers another client.
func TestCatalogKeepsItsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		listing, finish := make(chan struct{}), make(chan struct{})
		factory := &fakeFactory{register: true, onList: func(*fakeSession) {
			close(listing)
			<-finish
		}}
		m := newTestManager(t, factory, nil)
		spec := unwatchedFixture(t, "one")
		lease, other := acquire(t, m, spec, "client"), acquire(t, m, spec, "other")
		listed := make(chan error, 1)
		go func() {
			_, _, err := lease.Catalog(t.Context())
			listed <- err
		}()
		<-listing
		c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("updated"), 0o600), qt.IsNil)
		answered := make(chan error, 1)
		go func() {
			_, _, err := other.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search"}, 0)
			answered <- err
		}()
		synctest.Wait()
		c.Assert(factory.snapshot().opens, qt.Equals, 1)
		close(finish)
		c.Assert(<-listed, qt.IsNil)
		c.Assert(<-answered, qt.IsNil)
		c.Assert(factory.snapshot().opens, qt.Equals, 2)
	})
}

// An agent that works in a project keeps it loaded. As long as it asks nothing,
// this must not cost the checks of a project in use.
func TestLoadAheadKeepsAnIdleProjectCheap(t *testing.T) {
	c := qt.New(t)
	m := newTestManager(t, &fakeFactory{}, func(o *Options) { o.PollInterval, o.IdleTTL = time.Second, 5*time.Minute })
	spec := fixture(t, "ahead")
	// The file journal of Linux reads from the kernel, so a synctest bubble
	// cannot supply the time here.
	start := time.Now()
	now := start
	m.mu.Lock()
	m.now = func() time.Time { return now }
	m.mu.Unlock()
	contexts := func() int {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.entries)
	}
	var last time.Time
	checks := func(work func()) (count int) {
		for second := range 600 {
			if second%60 == 0 {
				work()
			}
			m.mu.Lock()
			now = now.Add(time.Second)
			m.mu.Unlock()
			m.sweep()
			m.mu.Lock()
			if e := m.entries[spec.Key]; e != nil && !e.observed.Equal(last) {
				count, last = count+1, e.observed
			}
			m.mu.Unlock()
		}
		return count
	}
	ahead := func() {
		lease, err := m.AcquireAhead(t.Context(), spec, "ahead", 1)
		c.Assert(err, qt.IsNil)
		c.Assert(lease.Release(), qt.IsNil)
	}
	checks(ahead)
	c.Check(checks(ahead), qt.Equals, 0) // no question in the last five minutes
	used, quiet := m.LastUse()
	c.Check(quiet, qt.IsTrue)
	c.Check(used, qt.Equals, start) // Nobody has asked since the load.
	c.Check(contexts(), qt.Equals, 1)

	asked := checks(func() { c.Assert(acquire(t, m, spec, "client").Release(), qt.IsNil) })
	c.Check(asked > 100, qt.IsTrue, qt.Commentf("%d checks", asked))
	checks(func() {}) // Without a use, the project is closed.
	c.Check(contexts(), qt.Equals, 0)
}

// A client can already wait for the load when its caller leaves, at a place that
// the manager does not see.
func TestLoadAheadGoesOnWithoutItsCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		started, finish := make(chan struct{}), make(chan struct{})
		factory := &fakeFactory{onOpen: func(ctx context.Context) error {
			close(started)
			select {
			case <-finish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		m := newTestManager(t, factory, nil)
		spec := unwatchedFixture(t, "ahead")
		ahead, cancel := context.WithCancel(t.Context())
		defer cancel()
		left := make(chan error, 1)
		go func() {
			_, err := m.AcquireAhead(ahead, spec, "ahead", 1)
			left <- err
		}()
		<-started
		cancel()
		c.Assert(<-left, qt.ErrorIs, context.Canceled)
		synctest.Wait()
		// Until the build ends, it counts for the limit.
		other := unwatchedFixture(t, "other")
		_, err := m.AcquireAhead(t.Context(), other, "ahead", 1)
		code(t, err, contract.CodeOverloaded)
		close(finish)
		c.Assert(acquire(t, m, spec, "client").Release(), qt.IsNil)
		c.Assert(factory.snapshot().opens, qt.Equals, 1)
	})
}
