package sourceview

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

// Reserve the remaining space without allocating a large workspace. One
// request can exhaust the allowance while a second one is answering.
func TestReadingMemoryLimit(t *testing.T) {
	c := qt.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "a.go")
	view := &View{Root: dir, Modules: []Module{{Directory: dir}}, MaxFiles: 10}
	write := func(name string) {
		c.Assert(os.WriteFile(path, []byte("package "+name+"\n"), 0o600), qt.IsNil)
	}
	ctx, end := WithReading(t.Context())
	t.Cleanup(end)
	read := func() []byte {
		tree, err := view.files(ctx)
		c.Assert(err, qt.IsNil)
		c.Assert(tree.Files, qt.HasLen, 1)
		data, ok := tree.read(ctx, tree.Files[0])
		c.Assert(tree.Close(), qt.IsNil)
		c.Assert(ok, qt.IsTrue)
		return data
	}
	initial := sharedBytes.Load()
	full, free := WithReading(context.Background())
	t.Cleanup(free)
	c.Assert(readingOf(full).keep(maxSharedBytes-initial), qt.IsTrue)
	write("first")
	c.Assert(string(read()), qt.Equals, "package first\n")
	write("second")
	c.Assert(string(read()), qt.Equals, "package second\n")
	c.Assert(sharedBytes.Load(), qt.Equals, int64(maxSharedBytes))
	free()
	data := read()
	c.Assert(sharedBytes.Load(), qt.Equals, initial+int64(cap(data)))
	write("third")
	c.Assert(string(read()), qt.Equals, "package second\n")
	end()
	c.Assert(sharedBytes.Load(), qt.Equals, initial)
	c.Assert(readingOf(ctx).trees, qt.IsNil)
	c.Assert(string(read()), qt.Equals, "package third\n")
}
