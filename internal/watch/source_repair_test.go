package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestOneSourceRepairMatchesFullInventory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS source repair")
	}
	c := qt.New(t)
	root := t.TempDir()
	options, err := Pin(testOptions(root))
	c.Assert(err, qt.IsNil)
	for i := range 12 {
		dir := filepath.Join(root, fmt.Sprintf("p%02d", i))
		c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
		for j := range 24 {
			write(t, filepath.Join(dir, fmt.Sprintf("f%02d.go", j)), "package p\nfunc Value() int { return 1 }\n")
		}
	}
	selected := filepath.Join(root, "p00", "f00.go")
	other := filepath.Join(root, "p11", "f01.go")
	stamp := time.Unix(1600000000, 0)
	c.Assert(os.Chtimes(selected, stamp, stamp), qt.IsNil)
	old, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(old.reuseTree, qt.IsNotNil)
	fingerprint := old.Entries[selected]
	if fingerprint.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		t.Skip("filesystem does not expose a reusable generation")
	}

	write(t, selected, "package p\nfunc Value() int { return 2 }\n")
	c.Assert(os.Chtimes(selected, stamp, stamp), qt.IsNil)
	verify := func(previous Snapshot) Snapshot {
		t.Helper()
		next, reused, err := reuseOneChangedSource(t.Context(), options, previous)
		c.Assert(err, qt.IsNil)
		c.Assert(reused, qt.IsTrue)
		exact, err := Scan(t.Context(), options)
		c.Assert(err, qt.IsNil)
		c.Assert(next.Revision, qt.Equals, exact.Revision)
		c.Assert(next.Entries, qt.DeepEquals, exact.Entries)
		c.Assert(next.HashedBytes, qt.Equals, next.Entries[selected].Size)
		return next
	}
	seen := verify(old)
	c.Assert(old.Entries[selected], qt.Equals, fingerprint)
	c.Assert(seen.Revision, qt.Not(qt.Equals), old.Revision)
	write(t, selected, "package p\nfunc Value() int { return 100 }\n")
	seen = verify(seen)
	write(t, selected, "package p\nfunc Value() int { return 3 }\n")
	write(t, other, "package p\nfunc Value() int { return 4 }\n")
	_, reused, err := reuseOneChangedSource(t.Context(), options, seen)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	latest, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, selected, "package p\nfunc Value() int { return 5 }\n")
	write(t, filepath.Join(root, "p10", "new.go"), "package p\n")
	_, reused, err = reuseOneChangedSource(t.Context(), options, latest)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	latest, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	temp := filepath.Join(filepath.Dir(selected), ".atomic-save")
	write(t, temp, "package p\nfunc Value() int { return 800 }\n")
	c.Assert(os.Rename(temp, selected), qt.IsNil)
	afterRename := verify(latest)
	c.Assert(afterRename.Entries[selected].ReuseIdentity, qt.Not(qt.Equals), latest.Entries[selected].ReuseIdentity)
	link := filepath.Join(filepath.Dir(selected), ".alias")
	c.Assert(os.Symlink(other, link), qt.IsNil)
	c.Assert(os.Rename(link, selected), qt.IsNil)
	_, reused, err = reuseOneChangedSource(t.Context(), options, afterRename)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
}
