package manager

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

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

func TestIndexedIdleMaintenanceDefersObservationToRequest(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-maintenance")
	spec.Indexed = true
	var calls atomic.Int64
	factory := observedIndexFactory{fakeFactory: &fakeFactory{}, verify: func(ctx context.Context) (bool, error) {
		calls.Add(1)
		return true, ctx.Err()
	}}
	m := newTestManager(t, factory, nil)
	lease := acquire(t, m, spec, "reader")
	m.sweep()
	c.Assert(calls.Load(), qt.Equals, int64(0))
	result, accepted, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(result, qt.IsNotNil)
	c.Assert(accepted.Fresh, qt.IsTrue)
	c.Assert(lease.Metadata().Fresh, qt.IsTrue)
	c.Assert(calls.Load(), qt.Equals, int64(1))
}

func TestIndexedRequestRejectsChangedContentWithoutIdlePolling(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "indexed-idle")
	spec.Indexed = true
	m := newTestManager(t, &fakeFactory{}, nil)
	lease := acquire(t, m, spec, "reader")
	before := lease.Metadata()
	c.Assert(before.Fresh, qt.IsTrue)
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)
	m.sweep()
	// Status reports the last verified publication. The request remains the
	// correctness boundary and must discover the saved change before delivery.
	c.Assert(lease.Metadata().Fresh, qt.IsTrue)
	result, after, err := lease.CallTool(t.Context(), &mcp.CallToolParams{Name: "goplsd_index_definition"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, result), qt.Equals, "changed")
	c.Assert(after.Identity.Generation > before.Identity.Generation, qt.IsTrue)
}
