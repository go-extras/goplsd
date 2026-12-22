//go:build linux

package manager

import (
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestStatusNamesTheReasonForFullScans(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	for _, observation := range []*watch.Observation[watch.Snapshot]{index.entry.indexedInventory, native.entry.nativeInventory} {
		_, err := observation.Observe(t.Context())
		c.Assert(err, qt.IsNil)
	}
	_, journal, err := watch.ScanTracked(t.Context(), index.entry.watchOptions, watch.Snapshot{})
	c.Assert(err, qt.IsNil)
	if journal != nil {
		c.Assert(journal.Close(), qt.IsNil)
	}
	contexts := m.Status().Contexts
	c.Assert(contexts, qt.HasLen, 2)
	for _, status := range contexts {
		c.Assert(status.FullScans == "", qt.Equals, journal != nil, qt.Commentf("%+v", status))
	}
}
