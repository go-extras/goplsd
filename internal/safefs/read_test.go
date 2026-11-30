package safefs

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"
)

func rootFixture(t *testing.T) (string, *os.Root) {
	t.Helper()
	c := qt.New(t)
	path := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(path, "source"), []byte("original"), 0o600), qt.IsNil)
	root, err := OpenRoot(path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	return path, root
}

func TestReadAndHashUseSharedHandlesAndEnforceLimits(t *testing.T) {
	c := qt.New(t)
	_, root := rootFixture(t)
	opened, err := root.Open("source")
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(opened.Close(), qt.IsNil) }()
	content, info, err := ReadFile(t.Context(), root, "source", 8)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "original")
	c.Assert(info.Size(), qt.Equals, int64(8))
	digest, _, err := HashFile(t.Context(), root, "source", 8)
	c.Assert(err, qt.IsNil)
	c.Assert(digest, qt.Equals, sha256.Sum256(content))
	_, _, err = ReadFile(t.Context(), root, "source", 7)
	c.Assert(err, qt.ErrorIs, ErrTooLarge)
	_, _, err = ReadFile(t.Context(), root, "missing", 8)
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = ReadFile(ctx, root, "source", 8)
	c.Assert(err, qt.ErrorIs, context.Canceled)
}

func TestHashObservedFileRejectsSubstitutedEntry(t *testing.T) {
	c := qt.New(t)
	path, root := rootFixture(t)
	before, err := root.Lstat("source")
	c.Assert(err, qt.IsNil)
	digest, checked, err := HashObservedFile(t.Context(), root, "source", before, 8, make([]byte, 8))
	c.Assert(err, qt.IsNil)
	c.Assert(digest, qt.Equals, sha256.Sum256([]byte("original")))
	c.Assert(os.SameFile(before, checked), qt.IsTrue)

	name := filepath.Join(path, "source")
	c.Assert(os.Rename(name, filepath.Join(path, "old")), qt.IsNil)
	c.Assert(os.WriteFile(name, []byte("modified"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(name, before.ModTime(), before.ModTime()), qt.IsNil)
	_, _, err = HashObservedFile(t.Context(), root, "source", before, 8, make([]byte, 8))
	c.Assert(err, qt.ErrorIs, ErrChanged)
}

func TestHashObservedPrefixChecksNameAndContentAfterReading(t *testing.T) {
	for _, test := range []struct {
		name    string
		replace bool
	}{
		{"same-stat atomic replacement", true},
		{"same-object size change", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			path, root := rootFixture(t)
			before, err := root.Lstat("source")
			c.Assert(err, qt.IsNil)
			// The selector is called after the checked descriptor supplied the
			// prefix and before the reader certifies the final pathname.
			selectPrefix := func(probe []byte) int {
				c.Assert(string(probe), qt.Equals, "orig")
				name := filepath.Join(path, "source")
				if test.replace {
					c.Assert(os.Rename(name, filepath.Join(path, "retired")), qt.IsNil)
					c.Assert(os.WriteFile(name, []byte("modified"), 0o600), qt.IsNil)
					c.Assert(os.Chtimes(name, before.ModTime(), before.ModTime()), qt.IsNil)
				} else {
					c.Assert(os.Truncate(name, 5), qt.IsNil)
				}
				return len(probe)
			}
			digest, info, prefix, err := HashObservedPrefix(t.Context(), root, "source", before, 16, make([]byte, 4), make([]byte, 4), selectPrefix)
			c.Assert(err, qt.ErrorIs, ErrChanged)
			c.Assert(info, qt.IsNil)
			c.Assert(prefix, qt.Equals, 0)
			c.Assert(digest, qt.Equals, [sha256.Size]byte{})
		})
	}
}

func symlinkFixture(t *testing.T, target, path string) {
	t.Helper()
	err := os.Symlink(target, path)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	qt.New(t).Assert(err, qt.IsNil)
}

func TestAnchoredReadsCannotFollowReplacedRoot(t *testing.T) {
	c := qt.New(t)
	parent, outside := t.TempDir(), t.TempDir()
	path := filepath.Join(parent, "selected")
	c.Assert(os.Mkdir(path, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(path, "source"), []byte("original"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(outside, "source"), []byte("foreign"), 0o600), qt.IsNil)
	root, err := OpenRoot(path)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(root.Close(), qt.IsNil) }()
	c.Assert(os.Rename(path, filepath.Join(parent, "retired")), qt.IsNil)
	symlinkFixture(t, outside, path)
	content, _, err := ReadFile(t.Context(), root, "source", 32)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "original")
	_, _, err = ReadFile(t.Context(), root, "../source", 32)
	c.Assert(err, qt.IsNotNil)
}

func TestOpenRootDoesNotPreventDirectoryRename(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	path := filepath.Join(parent, "selected")
	c.Assert(os.Mkdir(path, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(path, "source"), []byte("original"), 0o600), qt.IsNil)
	root, err := OpenRoot(path)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(root.Close(), qt.IsNil) }()
	c.Assert(os.Rename(path, filepath.Join(parent, "renamed")), qt.IsNil)
	content, _, err := ReadFile(t.Context(), root, "source", 32)
	c.Assert(err, qt.IsNil)
	c.Assert(string(content), qt.Equals, "original")
}

func TestFinalSymlinksAreNotRegularEndpoints(t *testing.T) {
	c := qt.New(t)
	path, root := rootFixture(t)
	symlinkFixture(t, "source", filepath.Join(path, "link"))
	_, _, err := ReadFile(t.Context(), root, "link", 32)
	c.Assert(err, qt.ErrorIs, ErrNotRegular)
	symlinkFixture(t, "absent", filepath.Join(path, "dangling"))
	_, _, err = ReadFile(t.Context(), root, "dangling", 32)
	c.Assert(err, qt.ErrorIs, ErrNotRegular)
}
