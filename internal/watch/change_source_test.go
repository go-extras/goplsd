package watch

import (
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestChangeJournalCoalescesOrderedPathsAndSequences(t *testing.T) {
	c := qt.New(t)
	journal := newChangeJournal(4)
	journal.record(PathChange{Path: "/root/z.go", Mask: ChangeCreated}, false)
	journal.record(PathChange{Path: "/root/a.go", Mask: ChangeModified}, false)
	journal.record(PathChange{Path: "/root/z.go", Mask: ChangeModified}, false)

	c.Assert(journal.cursor(), qt.Equals, uint64(3))
	select {
	case <-journal.wake:
	default:
		t.Fatal("journal did not publish a wakeup")
	}
	batch := journal.drain()
	c.Assert(batch.First, qt.Equals, uint64(1))
	c.Assert(batch.Through, qt.Equals, uint64(3))
	c.Assert(batch.Reconcile, qt.IsFalse)
	c.Assert(batch.Changes, qt.DeepEquals, []PathChange{
		{Path: "/root/a.go", Mask: ChangeModified},
		{Path: "/root/z.go", Mask: ChangeCreated | ChangeModified},
	})
	c.Assert(journal.drain().First, qt.Equals, uint64(0))
}

func TestChangeJournalFailsClosedWhenPathBudgetIsExceeded(t *testing.T) {
	c := qt.New(t)
	journal := newChangeJournal(1)
	journal.record(PathChange{Path: "/root/a.go", Mask: ChangeModified}, false)
	journal.record(PathChange{Path: "/root/b.go", Mask: ChangeModified}, false)

	batch := journal.drain()
	c.Assert(batch.First, qt.Equals, uint64(1))
	c.Assert(batch.Through, qt.Equals, uint64(2))
	c.Assert(batch.Reconcile, qt.IsTrue)
	c.Assert(batch.Changes, qt.HasLen, 0)
}

func TestChangeJournalGapDominatesLaterPaths(t *testing.T) {
	c := qt.New(t)
	journal := newChangeJournal(4)
	journal.record(PathChange{Path: "/root/a.go", Mask: ChangeModified}, false)
	journal.record(PathChange{}, true)
	journal.record(PathChange{Path: "/root/b.go", Mask: ChangeCreated}, false)

	batch := journal.drain()
	c.Assert(batch.Through, qt.Equals, uint64(3))
	c.Assert(batch.Reconcile, qt.IsTrue)
	c.Assert(batch.Changes, qt.HasLen, 0)
}
