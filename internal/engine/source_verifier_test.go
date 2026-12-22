//go:build darwin || linux

package engine

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// sourceTempDir returns a resolved temporary directory, or skips the test
// when the directory is on a filesystem that source verification does not
// trust, such as overlayfs in a container. The verifier then declines every
// scan, and the engine loads as without it.
func sourceTempDir(t *testing.T) string {
	t.Helper()
	c := qt.New(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	fd, err := unix.Open(dir, directoryFlags, 0)
	c.Assert(err, qt.IsNil)
	supported := sourceFilesystem(fd)
	c.Assert(unix.Close(fd), qt.IsNil)
	if !supported {
		t.Skip("TMPDIR is on a filesystem that source verification does not support")
	}
	return dir
}

func TestSourceListProof(t *testing.T) {
	c := qt.New(t)
	base := sourceTempDir(t)
	ctx := t.Context()
	root, sdk, mod := filepath.Join(base, "repo"), filepath.Join(base, "sdk"), filepath.Join(base, "mod")
	bin := filepath.Join(sdk, "bin")
	for _, dir := range []string{root, bin, mod} {
		c.Assert(os.MkdirAll(dir, 0700), qt.IsNil)
	}
	write := func(path, text string) {
		t.Helper()
		c.Assert(os.WriteFile(path, []byte(text), 0600), qt.IsNil)
	}
	goCmd := filepath.Join(bin, "go")
	write(goCmd, "")
	// #nosec G302 -- The mock SDK needs an executable go command for path lookup.
	c.Assert(os.Chmod(goCmd, 0700), qt.IsNil)
	t.Setenv("PATH", bin)
	goMod := filepath.Join(root, "go.mod")
	write(goMod, "module example.com/m\ngo 1.27\n")
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	current := func(want bool) [32]byte {
		t.Helper()
		got, _, ok := v.verify(ctx, root, sdk, mod)
		c.Assert(ok, qt.Equals, want)
		c.Assert(v.scans, qt.HasLen, 0)
		return got
	}
	before := current(true)
	c.Assert(current(true), qt.Equals, before)
	for _, path := range []string{filepath.Join(root, "broken.go"), filepath.Join(sdk, "go.env"), filepath.Join(mod, "external.go")} {
		write(path, "package a\n")
		old := time.Now().Add(-time.Hour)
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		after := current(true)
		c.Assert(after, qt.Not(qt.Equals), before)
		// Preserve the length and restore the old mtime.
		write(path, "package b\n")
		c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		before = current(true)
		c.Assert(before, qt.Not(qt.Equals), after)
	}
	link := filepath.Join(mod, "alias")
	c.Assert(os.Symlink(root, link), qt.IsNil)
	current(false)
	c.Assert(os.Remove(link), qt.IsNil)
	write(goMod, "module example.com/m\ngo 1.27\nreplace example.com/n => ../other\n")
	current(false)
	write(goMod, "invalid module")
	current(false)
}

func TestSourceListDownloadDirectoryFence(t *testing.T) {
	c := qt.New(t)
	dir := sourceTempDir(t)
	versions := filepath.Join(dir, "cache", "download", "example.com", "m", "@v")
	c.Assert(os.MkdirAll(versions, 0o700), qt.IsNil)
	digest := func(modules bool) sourceDigest {
		t.Helper()
		result, err := directoryDigest(t.Context(), sourceRoot{path: dir, moduleCache: modules})
		c.Assert(err, qt.IsNil)
		return result
	}
	before, checkout := digest(true), digest(false)
	tmp := filepath.Join(versions, "v1.0.0.zip123.tmp")
	c.Assert(os.WriteFile(tmp, []byte("tmp"), 0o600), qt.IsNil)
	c.Assert(digest(true).inputs, qt.Not(qt.Equals), before.inputs)
	c.Assert(os.Remove(tmp), qt.IsNil)
	old := time.Now().Add(-time.Hour)
	c.Assert(os.Chtimes(versions, old, old), qt.IsNil)
	after := digest(true)
	c.Assert(after.inputs, qt.Equals, before.inputs)
	c.Assert(after.fence, qt.Not(qt.Equals), before.fence)
	c.Assert(digest(false).inputs, qt.Not(qt.Equals), checkout.inputs)
	for _, file := range []string{"v1.0.0.ziphash", "v1.0.0.partial", "v1.0.0.mod", "v1.0.0.lock"} {
		path := filepath.Join(versions, file)
		c.Assert(os.WriteFile(path, []byte("payload"), 0o600), qt.IsNil)
		c.Assert(digest(true).inputs, qt.Not(qt.Equals), before.inputs)
		c.Assert(os.Remove(path), qt.IsNil)
	}
}

func TestSourceListScanLifetime(t *testing.T) {
	c := qt.New(t)
	dir := sourceTempDir(t)
	name := filepath.Join(dir, "x")
	c.Assert(os.WriteFile(name, []byte("x"), 0600), qt.IsNil)
	one, err := directoryDigest(t.Context(), sourceRoot{path: dir})
	c.Assert(err, qt.IsNil)
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	var group sync.WaitGroup
	for range 24 {
		group.Go(func() {
			got, err := v.observe(t.Context(), sourceRoot{path: dir})
			if err != nil || got.inputs != one.inputs || got.fence != one.fence || got.files != nil {
				t.Errorf("inconsistent observation, error %v", err)
			}
		})
	}
	group.Wait()
	c.Assert(v.scans, qt.HasLen, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = v.observe(ctx, sourceRoot{path: dir})
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(v.scans, qt.HasLen, 0)
	c.Assert(os.Rename(name, filepath.Join(dir, "y")), qt.IsNil)
	two, err := v.observe(t.Context(), sourceRoot{path: dir})
	c.Assert(err, qt.IsNil)
	c.Assert(two.inputs, qt.Not(qt.Equals), one.inputs)
}
