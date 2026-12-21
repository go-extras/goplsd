package engine

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestSiblingSourceProof(t *testing.T) {
	c := qt.New(t)
	base := sourceTempDir(t)
	ctx := t.Context()
	sdk, cache := filepath.Join(base, "sdk"), filepath.Join(base, "modules")
	bin := filepath.Join(sdk, "bin")
	for _, d := range []string{bin, cache} {
		c.Assert(os.MkdirAll(d, 0o700), qt.IsNil)
	}
	command := filepath.Join(bin, "go")
	c.Assert(os.WriteFile(command, nil, 0o600), qt.IsNil)
	// #nosec G302 -- The isolated fake SDK needs an executable for LookPath.
	c.Assert(os.Chmod(command, 0o700), qt.IsNil)
	t.Setenv("PATH", bin)
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	module := map[string]string{"go.mod": "module example.org/p\ngo 1.27\n", "a/answer.go": "package a\nconst X=1\n", "b/data": ""}
	first, second := writeWorktree(t, module), writeWorktree(t, module)
	var inputs [2][32]byte
	var external [32]byte
	var initial map[string][32]byte
	for i, root := range []string{first, second} {
		c.Assert(os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+filepath.Base(root)), 0o600), qt.IsNil)
		id, _, shared, files, ok := v.verifyModule(ctx, root, sdk, cache)
		c.Assert(ok, qt.IsTrue)
		c.Assert(files, qt.HasLen, 6)
		for name, value := range module {
			c.Assert(files[name], qt.Equals, sha256.Sum256([]byte(value)))
		}
		inputs[i] = id
		if i == 0 {
			external, initial = shared, files
		} else {
			c.Assert(shared, qt.Equals, external)
			c.Assert(files, qt.DeepEquals, initial)
		}
	}
	c.Assert(inputs[0], qt.Not(qt.Equals), inputs[1])
	name := "a/answer.go"
	path := filepath.Join(second, name)
	st, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	content := []byte("package a\nconst X=2\n")
	c.Assert(os.WriteFile(path, content, 0o600), qt.IsNil)
	c.Assert(os.Chtimes(path, time.Unix(1, 0), st.ModTime()), qt.IsNil)
	_, _, same, files, ok := v.verifyModule(ctx, second, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(same, qt.Equals, external)
	c.Assert(files[name], qt.Equals, sha256.Sum256(content))
	c.Assert(initial[name], qt.Not(qt.Equals), files[name])
	read, ok := readModuleSource(ctx, second, name)
	c.Assert(ok, qt.IsTrue)
	c.Assert(read, qt.DeepEquals, content)
	c.Assert(os.WriteFile(filepath.Join(cache, "new"), nil, 0o600), qt.IsNil)
	_, _, other, files, ok := v.verifyModule(ctx, second, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(files[name], qt.Equals, sha256.Sum256(content))
	c.Assert(other, qt.Not(qt.Equals), external)
	c.Assert(os.Mkdir(filepath.Join(second, "empty"), 0o700), qt.IsNil)
	_, _, _, files, ok = v.verifyModule(ctx, second, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	_, hasEmpty := files["empty/"]
	c.Assert(hasEmpty, qt.IsTrue)
	for _, file := range []string{"../go.mod", "empty", "missing"} {
		_, ok := readModuleSource(ctx, second, file)
		c.Assert(ok, qt.IsFalse)
	}
	c.Assert(os.Truncate(path, 4<<20+1), qt.IsNil)
	_, _, _, files, ok = v.verifyModule(ctx, second, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(files, qt.IsNil)
	c.Assert(os.Remove(path), qt.IsNil)
	c.Assert(unix.Mkfifo(path, 0o600), qt.IsNil)
	_, ok = readModuleSource(ctx, second, name)
	c.Assert(ok, qt.IsFalse)
	_, _, _, _, ok = v.verifyModule(ctx, second, sdk, cache)
	c.Assert(ok, qt.IsFalse)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, ok = readModuleSource(canceled, first, name)
	c.Assert(ok, qt.IsFalse)
	c.Assert(v.scans, qt.HasLen, 0)
}
