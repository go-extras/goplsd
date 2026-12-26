package watch_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestUntouched(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(root string) error
		want   bool
	}{
		{name: "nothing", change: func(string) error { return nil }, want: true},
		{name: "new content", change: func(root string) error {
			return os.WriteFile(filepath.Join(root, "m.go"), []byte("package n\n"), 0o600)
		}},
		{name: "the same content again", change: func(root string) error {
			name := filepath.Join(root, "m.go")
			content, err := os.ReadFile(name) // #nosec G304 -- the test owns the file.
			if err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
			return os.WriteFile(name, content, 0o600) // #nosec G703 -- the test owns the file.
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := physicalDir(t)
			writeTree(t, root, listedModule())
			options, err := watch.Pin(watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
			c.Assert(err, qt.IsNil)
			before, err := watch.Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(test.change(root), qt.IsNil)
			after, err := watch.ScanReuse(t.Context(), options, before)
			c.Assert(err, qt.IsNil)
			c.Assert(watch.Untouched(before, after), qt.Equals, test.want)

			// A file that exists only for a moment.
			if identity := before.Entries[root].ReuseIdentity; test.want && identity != [len(identity)]byte{} {
				name := filepath.Join(root, "x.go")
				c.Assert(os.WriteFile(name, []byte("package x\n"), 0o600), qt.IsNil)
				c.Assert(os.Remove(name), qt.IsNil)
				after, err := watch.ScanReuse(t.Context(), options, before)
				c.Assert(err, qt.IsNil)
				c.Assert(after.Revision, qt.Equals, before.Revision)
				c.Assert(watch.Untouched(before, after), qt.IsFalse)
				t.Log("the root directory has a change identity")
			}
		})
	}
}
