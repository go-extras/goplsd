package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/watch"
)

type replacingFactory struct {
	*fakeFactory
	replacements atomic.Int32
}

func (f *replacingFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	fake, ok := session.(*fakeSession)
	if !ok {
		return nil, errors.New("fake factory returned an unexpected session")
	}
	return &replacingSession{fakeSession: fake, factory: f}, nil
}

// replacingSession cannot absorb any change.
type replacingSession struct {
	*fakeSession
	factory *replacingFactory
}

func (s *replacingSession) ReconcileSnapshot(context.Context, uint64, watch.Snapshot, watch.Snapshot, func(context.Context, SnapshotLookup), func(context.Context) error) error {
	s.factory.replacements.Add(1)
	return ErrReplaceSession
}

// A reconciler that asks for replacement gets a new session within the same
// request; the context does not become degraded.
func TestReconcilerCanReplaceItsSession(t *testing.T) {
	c := qt.New(t)
	f := &replacingFactory{fakeFactory: &fakeFactory{}}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "replace")
	lease := acquire(t, m, spec, "reader")
	before := lease.Metadata()
	c.Assert(os.WriteFile(filepath.Join(spec.Root, "data.txt"), []byte("changed"), 0o600), qt.IsNil)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer, latest, err := lease.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0)
	c.Assert(err, qt.IsNil)
	c.Assert(resultText(t, answer), qt.Equals, "changed")
	c.Assert(latest.Fresh, qt.IsTrue)
	c.Assert(latest.Identity.Generation > before.Identity.Generation, qt.IsTrue)
	c.Assert(f.replacements.Load(), qt.Equals, int32(1))
	stats := f.snapshot()
	c.Assert(stats.opens, qt.Equals, 2)
	c.Assert(stats.closes, qt.Equals, 1)
	for _, state := range m.Status().Contexts {
		c.Assert(state.State, qt.Equals, "ready")
	}
}
