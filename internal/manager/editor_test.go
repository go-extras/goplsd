package manager

import (
	"context"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

type pinnedFactory struct {
	*fakeFactory
	pinned bool
}

func (f *pinnedFactory) TryDrainIdleShard(ctx context.Context, shard string) (bool, error) {
	if f.pinned {
		return false, nil
	}
	return true, f.DrainShard(ctx, shard)
}
func TestEditorPinBlocksAutomaticRecycleWithoutResettingBudget(t *testing.T) {
	c := qt.New(t)
	factory := &pinnedFactory{fakeFactory: &fakeFactory{}, pinned: true}
	m := newTestManager(t, factory, func(o *Options) { o.MaxSessionsPerShard = 1 })
	spec := fixture(t, "editor-shared")
	lease := acquire(t, m, spec, "disk")
	c.Assert(m.rotateIdleShard(t.Context(), spec.ShardKey), qt.IsNil)
	c.Assert(factory.snapshot().drains, qt.Equals, 0)
	m.mu.Lock()
	uses := m.shardUses[spec.ShardKey]
	last := m.lastDrain
	m.mu.Unlock()
	c.Assert(uses, qt.Equals, 1)
	c.Assert(last, qt.Equals, "editor_pinned")
	_, _, err := search(t, lease)
	code(t, err, contract.CodeResourceExhausted)
	factory.pinned = false
	c.Assert(m.rotateIdleShard(t.Context(), spec.ShardKey), qt.IsNil)
	c.Assert(factory.snapshot().drains, qt.Equals, 1)
	_, _, err = search(t, lease)
	c.Assert(err, qt.IsNil)
}
