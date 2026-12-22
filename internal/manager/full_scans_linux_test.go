//go:build linux

package manager

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestStatusNamesTheReasonForFullScans(t *testing.T) {
	c := qt.New(t)
	m, index, native := indexedAndNative(t)
	for _, status := range m.Status().Contexts {
		c.Assert(status.FullScans, qt.Equals, "")
	}

	// No journal follows a scope that is reached through a link.
	link := filepath.Join(t.TempDir(), "link")
	c.Assert(os.Symlink(index.entry.spec.Root, link), qt.IsNil)
	linked, err := watch.Pin(watch.Options{Roots: []string{link}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 100})
	c.Assert(err, qt.IsNil)
	index.entry.indexedInventory.Close()
	index.entry.indexedInventory = watch.NewSnapshotObservation(linked, watch.Snapshot{}, nil)

	// The request of the native context uses the observation of its indexed
	// peer, so both contexts have the same reason.
	_, err = m.scan(t.Context(), native.entry)
	c.Assert(err, qt.IsNil)
	c.Assert(native.entry.nativeInventory.FullScans(), qt.Equals, "")
	contexts := m.Status().Contexts
	c.Assert(contexts, qt.HasLen, 2)
	for _, status := range contexts {
		c.Assert(status.FullScans, qt.Equals, watch.FullScansFilesystem, qt.Commentf("%+v", status))
	}
}
