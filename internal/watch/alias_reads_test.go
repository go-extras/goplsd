package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func TestReadAliasedFileBindsTheObservedEndpoint(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	alias := filepath.Join(root, "file.go")
	first := filepath.Join(root, "first.txt")
	second := filepath.Join(root, "second.txt")
	excluded := filepath.Join(root, "excluded")
	c.Assert(os.Mkdir(excluded, 0o700), qt.IsNil)
	const content = "package test\n"
	for _, file := range []string{first, second, filepath.Join(excluded, "file.txt")} {
		write(t, file, content)
		old := time.Now().Add(-time.Hour).Truncate(time.Second)
		c.Assert(os.Chtimes(file, old, old), qt.IsNil)
	}
	symlink(t, "first.txt", alias)
	options := testOptions(root)
	options.Filters = []string{"-first.txt", "-second.txt"}
	options.ExcludedRoots = []string{excluded}
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	_, independentlySelected := before.Entries[first]
	c.Check(independentlySelected, qt.IsFalse)
	data, found, err := before.ReadAliasedFile(t.Context(), alias, int64(len(content)))
	c.Assert(err, qt.IsNil)
	c.Check(found, qt.IsTrue)
	c.Check(string(data), qt.Equals, content)
	data, found, err = before.ReadAliasedFile(t.Context(), alias, int64(len(content)-1))
	c.Check(err, qt.ErrorIs, safefs.ErrTooLarge)
	c.Check(found, qt.IsTrue)
	c.Check(data, qt.IsNil)

	c.Assert(os.Remove(alias), qt.IsNil)
	symlink(t, "second.txt", alias)
	data, found, err = before.ReadAliasedFile(t.Context(), alias, int64(len(content)))
	c.Check(err, qt.ErrorIs, safefs.ErrChanged)
	c.Check(found, qt.IsTrue)
	c.Check(data, qt.IsNil)
	after, err := ScanReuse(t.Context(), options, before)
	c.Assert(err, qt.IsNil)
	c.Check(after.Revision, qt.Not(qt.Equals), before.Revision)
	data, found, err = after.ReadAliasedFile(t.Context(), alias, int64(len(content)))
	c.Assert(err, qt.IsNil)
	c.Check(found, qt.IsTrue)
	c.Check(string(data), qt.Equals, content)

	c.Assert(os.Remove(alias), qt.IsNil)
	symlink(t, filepath.Join("excluded", "file.txt"), alias)
	data, found, err = after.ReadAliasedFile(t.Context(), alias, int64(len(content)))
	assertCode(t, err, contract.CodePermissionDenied)
	c.Check(found, qt.IsTrue)
	c.Check(data, qt.IsNil)
}

func TestReadAliasedFileSkipsRegularInputsUnderAnAliasedBase(t *testing.T) {
	c := qt.New(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	physical := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	checkout := filepath.Join(physical, "checkout")
	shallow := filepath.Join(physical, "dep")
	for _, directory := range []string{checkout, shallow} {
		c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
	}
	const work = "go 1.26.11\n\nuse ./checkout\n"
	write(t, filepath.Join(physical, "go.work"), work)
	write(t, filepath.Join(physical, "go.work.sum"), "")
	write(t, filepath.Join(checkout, "a.go"), "package fixture\n")
	write(t, filepath.Join(shallow, "dep.go"), "package dep\n")
	symlink(t, physical, alias)
	options := testOptions(checkout)
	options.Files = []string{filepath.Join(alias, "go.work"), filepath.Join(alias, "go.work.sum")}
	options.ShallowRoots = []string{filepath.Join(alias, "dep")}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	for _, path := range append(options.Files, filepath.Join(alias, "dep", "dep.go")) {
		c.Check(snapshot.Entries[path].Mode.IsRegular(), qt.IsTrue, qt.Commentf("missing regular input %s", path))
		data, found, err := snapshot.ReadAliasedFile(t.Context(), path, -1)
		c.Check(data, qt.IsNil)
		c.Check(found, qt.IsFalse, qt.Commentf("regular input %s was recorded as a source alias", path))
		c.Check(err, qt.IsNil)
	}
}
