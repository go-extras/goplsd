package watch

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestReadSourcesSkipsChangedFiles(t *testing.T) {
	c := qt.New(t)
	options := leftOutOptions(t)
	root := options.Roots[0]
	var paths []string
	for i := range 200 {
		paths = append(paths, put(t, root, "p/f"+strconv.Itoa(i)+".go", "package p // "+strconv.Itoa(i)+"\n"))
	}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, paths[0], "package p // changed\n")
	c.Assert(os.Remove(paths[1]), qt.IsNil)
	outside := filepath.Join(t.TempDir(), "outside.go")
	write(t, outside, "package outside\n")

	var mu sync.Mutex
	var got []string
	err = ReadSources(t.Context(), options, snapshot, append(slices.Clone(paths), outside), 1<<20, func(path string, data []byte) {
		mu.Lock()
		defer mu.Unlock()
		c.Check(snapshot.Entries[path].MatchesContent(data), qt.IsTrue)
		got = append(got, path)
	})
	c.Assert(err, qt.IsNil)
	slices.Sort(got)
	want := slices.Sorted(slices.Values(paths[2:]))
	c.Assert(got, qt.DeepEquals, want)
}
