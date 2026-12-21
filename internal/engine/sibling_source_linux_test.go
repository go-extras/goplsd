package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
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

// Cross-checkout inventories are optional. A budget miss in any one
// reader must disable the entire inventory without losing a valid key
// for the original checkout.
func TestSiblingSourceBranchLimits(t *testing.T) {
	c := qt.New(t)
	root := sourceTempDir(t)
	const dirs = 42 // exercise a second batch on the same parent
	const size = 1024
	expected := sourceFiles{}
	for _, prefix := range []string{"left", "right"} {
		expected[prefix+"/"] = [32]byte{}
		for i := range dirs {
			name := fmt.Sprintf("%s/d%d/", prefix, i)
			dir := filepath.Join(root, name)
			c.Assert(os.MkdirAll(dir, 0700), qt.IsNil)
			data := bytes.Repeat([]byte{byte(i)}, size)
			c.Assert(os.WriteFile(filepath.Join(dir, "x"), data, 0600), qt.IsNil)
			expected[name] = [32]byte{}
			expected[name+"x"] = sha256.Sum256(data)
		}
	}
	const bytesUsed = 2 * dirs * size
	scan := func(files int, capacity int64) sourceDigest {
		t.Helper()
		var st unix.Stat_t
		c.Assert(unix.Lstat(root, &st), qt.IsNil)
		tree := sourceTree{remaining: len(expected), h: sha256.New(), guard: sha256.New(),
			inventory: new(sourceInventoryBudget), files: make(sourceFiles)}
		tree.inventory.entries.Store(16384 - int64(files))
		tree.inventory.bytes.Store((64 << 20) - capacity)
		tree.write([]byte(root), &st, -1)
		c.Assert(tree.walk(t.Context(), unix.AT_FDCWD, root, &st, 0), qt.IsTrue)
		c.Assert(tree.remaining, qt.Equals, 0)
		got := sourceDigest{files: tree.files}
		tree.h.Sum(got.inputs[:0])
		tree.guard.Sum(got.fence[:0])
		return got
	}
	before, err := directoryDigest(t.Context(), sourceRoot{path: root, checkout: true})
	c.Assert(err, qt.IsNil)
	c.Assert(before.files, qt.DeepEquals, expected)
	verify := func(got sourceDigest, want sourceFiles) {
		t.Helper()
		c.Assert(got.inputs, qt.Equals, before.inputs)
		c.Assert(got.fence, qt.Equals, before.fence)
		c.Assert(got.files, qt.DeepEquals, want)
	}
	for range 3 {
		verify(scan(len(expected), bytesUsed), expected)
	}
	verify(scan(len(expected)-1, bytesUsed), nil)
	verify(scan(len(expected), bytesUsed-1), nil)
	// An unsupported child has the same effect even when the remaining
	// siblings and the second parent can supply complete inventories.
	path := filepath.Join(root, "left", "d7", "x")
	c.Assert(os.Truncate(path, 4<<20+1), qt.IsNil)
	got, err := directoryDigest(t.Context(), sourceRoot{path: root, checkout: true})
	c.Assert(err, qt.IsNil)
	c.Assert(got.files, qt.IsNil)
	c.Assert(got.inputs, qt.Not(qt.Equals), before.inputs)
}

// A second session on one root can take a same-root list but must never
// offer its abbreviated result to a sibling. Both proof paths still bind
// the checkout to the same live inputs.
func TestSiblingSourceOverlappingSessions(t *testing.T) {
	c := qt.New(t)
	base := sourceTempDir(t)
	sdk, cache := filepath.Join(base, "sdk"), filepath.Join(base, "modules")
	bin := filepath.Join(sdk, "bin")
	c.Assert(os.MkdirAll(bin, 0o700), qt.IsNil)
	c.Assert(os.MkdirAll(cache, 0o700), qt.IsNil)
	goFile := filepath.Join(bin, "go")
	c.Assert(os.WriteFile(goFile, nil, 0o600), qt.IsNil)
	// #nosec G302 -- The isolated fake SDK needs an executable for LookPath.
	c.Assert(os.Chmod(goFile, 0o700), qt.IsNil)
	t.Setenv("PATH", bin)

	module := map[string]string{"go.mod": "module example.org/p\ngo 1.27\n", "a.go": "package a\nconst X=1\n"}
	first, second := writeWorktree(t, module), writeWorktree(t, module)
	v := &sourceVerifier{scans: make(map[sourceRoot]*sourceScan)}
	one := v.enter(first)
	two := v.enter(second)
	original, fence, shared, files, ok := v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(files, qt.HasLen, len(module))
	other := v.enter(first)
	same, end, empty, none, ok := v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(same, qt.Equals, original)
	c.Assert(end, qt.Equals, fence)
	c.Assert(empty, qt.Equals, [32]byte{})
	c.Assert(none, qt.IsNil)
	_, _, external, unaffected, ok := v.verifyModule(t.Context(), second, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(external, qt.Equals, shared)
	c.Assert(unaffected, qt.DeepEquals, files)
	name := filepath.Join(first, "a.go")
	st, err := os.Stat(name)
	c.Assert(err, qt.IsNil)
	replacement := filepath.Join(first, "fresh")
	c.Assert(os.WriteFile(replacement, []byte("package a\nconst X=2\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(replacement, st.ModTime(), st.ModTime()), qt.IsNil)
	c.Assert(os.Rename(replacement, name), qt.IsNil)
	changed, _, _, none, ok := v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(changed, qt.Not(qt.Equals), original)
	c.Assert(none, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(cache, "x"), nil, 0o600), qt.IsNil)
	resolved, _, _, _, ok := v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(resolved, qt.Not(qt.Equals), changed)
	c.Assert(os.Symlink(name, filepath.Join(first, "alias")), qt.IsNil)
	_, _, _, _, ok = v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsFalse)
	c.Assert(os.Remove(filepath.Join(first, "alias")), qt.IsNil)
	one()
	_, _, _, restored, ok := v.verifyModule(t.Context(), first, sdk, cache)
	c.Assert(ok, qt.IsTrue)
	c.Assert(restored, qt.HasLen, len(module))
	c.Assert(restored["a.go"], qt.Not(qt.Equals), files["a.go"])
	two()
	other()
	c.Assert(v.sessions, qt.HasLen, 0)
	c.Assert(v.scans, qt.HasLen, 0)
}
