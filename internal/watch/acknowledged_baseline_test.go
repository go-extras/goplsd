package watch

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestAcknowledgedBaselinePreservesPendingChanges(t *testing.T) {
	for _, differing := range []bool{false, true} {
		name := "only matching registration"
		if differing {
			name = "older registration still has its undelivered changes"
		}
		t.Run(name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			primary := filepath.Join(root, "first.go")
			other := filepath.Join(root, "second.go")
			write(t, primary, "package p\n")
			write(t, other, "package p\n")
			set, err := New(testOptions(root))
			c.Assert(err, qt.IsNil)
			defer set.Close()
			raw := json.RawMessage(`{"watchers":[{"globPattern":"**/*.go","kind":7}]}`)
			if differing {
				c.Assert(set.Register("older", raw), qt.IsNil)
				write(t, other, "package q\n")
			}
			previous, err := Scan(t.Context(), set.options)
			c.Assert(err, qt.IsNil)
			c.Assert(set.Register("matched", raw), qt.IsNil)
			write(t, primary, "package q\n")
			next, err := Scan(t.Context(), set.options)
			c.Assert(err, qt.IsNil)
			c.Assert(set.AdvanceAcknowledgedBaseline(previous, next), qt.Equals, 1)
			c.Assert(set.MatchesObservedRevision(next.Revision), qt.Equals, !differing)
			var received []Event
			c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error {
				received = append(received, events...)
				return nil
			}), qt.IsNil)
			if differing {
				c.Assert(received, qt.DeepEquals, []Event{{PathURI(primary), Changed}, {PathURI(other), Changed}})
			} else {
				c.Assert(received, qt.HasLen, 0)
			}
			c.Assert(set.MatchesObservedRevision(next.Revision), qt.IsTrue)
			write(t, other, "package r\n")
			changed, err := Scan(t.Context(), set.options)
			c.Assert(err, qt.IsNil)
			c.Assert(set.MatchesObservedRevision(changed.Revision), qt.IsFalse)
			received = nil
			c.Assert(set.Poll(t.Context(), func(_ context.Context, events []Event) error {
				received = append(received, events...)
				return nil
			}), qt.IsNil)
			c.Assert(received, qt.DeepEquals, []Event{{PathURI(other), Changed}})
			c.Assert(set.MatchesObservedRevision(changed.Revision), qt.IsTrue)
			set.MarkDegraded()
			c.Assert(set.MatchesObservedRevision(changed.Revision), qt.IsFalse)
			set.Close()
			c.Assert(set.MatchesObservedRevision(changed.Revision), qt.IsFalse)
		})
	}
}
