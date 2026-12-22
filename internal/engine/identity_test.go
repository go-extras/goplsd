package engine

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestEmbeddedBuildIdentity(t *testing.T) {
	c := qt.New(t)
	exe, err := os.Executable()
	c.Assert(err, qt.IsNil)
	// #nosec G304 -- This is the running test executable.
	f, err := os.Open(exe)
	c.Assert(err, qt.IsNil)
	h := sha256.New()
	_, err = io.Copy(h, f)
	c.Assert(f.Close(), qt.IsNil)
	c.Assert(err, qt.IsNil)

	id := new(Factory).Identity()
	c.Assert(id, qt.Contains, runtime.Version())
	c.Assert(id, qt.Not(qt.Contains), "@(devel)")
	c.Assert(id, qt.Contains, fmt.Sprintf("%x", h.Sum(nil)))
	c.Assert(id, qt.Equals, Identity())
}

func TestLocalEngineReplacementsOmitTheirPath(t *testing.T) {
	c := qt.New(t)
	const gopls = "golang.org/x/tools/gopls"
	dep := &debug.Module{Path: gopls, Version: "v0.25.0"}
	deps := []*debug.Module{dep}
	c.Assert(coreModuleIdentity(deps), qt.Equals, "embedded:"+gopls+"@v0.25.0")

	dep.Replace = &debug.Module{Path: "../private/gopls"}
	c.Assert(coreModuleIdentity(deps), qt.Equals, "embedded")
	dep.Replace.Version = "(devel)"
	c.Assert(coreModuleIdentity(deps), qt.Equals, "embedded")

	dep.Replace = &debug.Module{Path: "example.org/fork/gopls", Version: "v0.25.0-fork.1"}
	c.Assert(coreModuleIdentity(deps), qt.Equals, "embedded:example.org/fork/gopls@v0.25.0-fork.1")
}

func TestEmbeddedCacheMigration(t *testing.T) {
	c := qt.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "goplsd")
	copyPath := filepath.Join(dir, "installed")
	c.Assert(os.WriteFile(path, []byte("first"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(copyPath, []byte("first"), 0o600), qt.IsNil)
	var bound [][32]byte
	bind := func(sum [32]byte) bool {
		bound = append(bound, sum)
		return true
	}
	first := binaryIdentity(path, bind)
	c.Assert(first, qt.Equals, binaryIdentity(copyPath, bind))
	info, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(path, []byte("other"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(path, info.ModTime(), info.ModTime()), qt.IsNil)
	c.Assert(binaryIdentity(path, bind), qt.Not(qt.Equals), first)

	missing := filepath.Join(dir, "missing")
	c.Assert(binaryIdentity(missing, bind), qt.Not(qt.Equals), binaryIdentity(missing, bind))
	c.Assert(binaryIdentity("", bind), qt.Contains, "process:")
	a, b := sha256.Sum256([]byte("first")), sha256.Sum256([]byte("other"))
	c.Assert(bound, qt.DeepEquals, [][32]byte{a, a, b})
	c.Assert(binaryIdentity(path, func([32]byte) bool { return false }), qt.Contains, "process:")
}
