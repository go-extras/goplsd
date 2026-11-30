package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/watch"
)

type observedIndexFactory struct {
	*fakeFactory
	verify func(context.Context) (bool, error)
}

func (f observedIndexFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	return observedIndexSession{Session: session, verify: f.verify}, nil
}

type observedIndexSession struct {
	Session
	verify func(context.Context) (bool, error)
}

func (s observedIndexSession) SnapshotCurrent(ctx context.Context) (bool, error) {
	return s.verify(ctx)
}

func TestIndexedRequestProceedsWhileOldMaintenanceIOIsBlocked(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-maintenance")
	spec.Indexed = true
	started, canceled, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	var calls atomic.Int64
	factory := observedIndexFactory{fakeFactory: &fakeFactory{}, verify: func(ctx context.Context) (bool, error) {
		if calls.Add(1) != 1 {
			return true, nil
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		<-unblock // Model already-started I/O that cannot abort immediately.
		return false, nil
	}}
	m := newTestManager(t, factory, nil)
	t.Cleanup(release)
	lease := acquire(t, m, spec, "reader")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { m.sweep(); close(done) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("maintenance did not start a verification")
	}
	result, accepted, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(result, qt.IsNotNil)
	c.Assert(accepted.Fresh, qt.IsTrue)
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("foreground request did not cancel background verification")
	}
	release()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("background verification did not return")
	}
	c.Assert(lease.Metadata().Fresh, qt.IsTrue)
	c.Assert(calls.Load(), qt.Equals, int64(2))
}

func TestIndexedIdleMaintenanceRejectsChangedContent(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-idle")
	spec.Indexed = true
	m := newTestManager(t, &fakeFactory{}, nil)
	lease := acquire(t, m, spec, "reader")
	before := lease.Metadata()
	c.Assert(before.Fresh, qt.IsTrue)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	m.sweep()
	c.Assert(lease.Metadata().Fresh, qt.IsFalse)
	result, after, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "changed")
	c.Assert(after.Identity.Generation > before.Identity.Generation, qt.IsTrue)
}
