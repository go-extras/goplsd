package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func smallLeafFixture(t testing.TB, count, files int) (*bulkDirectoryProof, *os.File, Snapshot, int) {
	t.Helper()
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for i := range count {
		path := filepath.Join(root, fmt.Sprintf("pkg-%03d", i))
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		for n := range files {
			file := filepath.Join(path, fmt.Sprintf("input-%d.go", n))
			if err := os.WriteFile(file, []byte("package leaf\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(file, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The larger record layout must check ordinary files in the parent too.
	parentFile := filepath.Join(root, "sibling.go")
	if err := os.WriteFile(parentFile, []byte("package root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(parentFile, old, old); err != nil {
		t.Fatal(err)
	}
	snap, err := Scan(t.Context(), Options{Roots: []string{root}, MaxFiles: 10000, MaxBytes: 1 << 25, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	if snap.reuseTree == nil {
		t.Fatal("missing snapshot reuse manifest")
	}
	// #nosec G304 -- The test owns the temporary directory.
	f, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	proof := &bulkDirectoryProof{}
	proof.prepareDeep(snap.reuseTree)
	if !proof.verifyDeepFilesystem(f, info) {
		t.Skip("APFS required")
	}
	return proof, f, snap, snap.reuseTree.roots[0]
}

func TestSmallLeafBulkProof(t *testing.T) {
	c := qt.New(t)
	proof, root, snap, i := smallLeafFixture(t, 128, 2)
	tree := snap.reuseTree
	fd := int(root.Fd())
	cut := time.Now().Add(-2 * time.Second)
	check := func() bool {
		clear(proof.seen)
		_, err := root.Seek(0, 0)
		c.Assert(err, qt.IsNil)
		return proof.walkContents(t.Context(), fd, tree, snap.Entries, i, cut)
	}
	c.Assert(check(), qt.IsTrue)
	var leaves int
	for _, ok := range proof.provedLeaf {
		if ok {
			leaves++
		}
	}
	c.Assert(leaves, qt.Equals, 128)
	parentFile := filepath.Join(root.Name(), "sibling.go")
	c.Assert(os.Chmod(parentFile, 0o400), qt.IsNil)
	c.Assert(check(), qt.IsFalse)
	c.Assert(os.Chmod(parentFile, 0o600), qt.IsNil)
	c.Assert(check(), qt.IsTrue)
	node := tree.nodes[tree.nodes[i].firstChild]
	path := node.path
	input := filepath.Join(path, "input-0.go")
	entry := snap.Entries[path]
	original := entry
	entry.ReuseIdentity = [reuseIdentitySize]byte{}
	snap.Entries[path] = entry
	// A missing generation must clear the previous result and enumerate.
	c.Assert(check(), qt.IsTrue)
	c.Assert(proof.provedLeaf[node.directory], qt.IsFalse)
	snap.Entries[path] = original
	c.Assert(check(), qt.IsTrue)
	c.Assert(proof.provedLeaf[node.directory], qt.IsTrue)
	c.Assert(os.Chmod(input, 0o400), qt.IsNil)
	c.Assert(check(), qt.IsFalse)
	c.Assert(os.Chmod(input, 0o600), qt.IsNil)
	c.Assert(check(), qt.IsTrue)
	young := time.Now()
	cut = young.Add(-2 * time.Second)
	c.Assert(os.Chtimes(input, young, young), qt.IsNil)
	c.Assert(check(), qt.IsFalse)
	old := snap.Entries[input].Modified
	c.Assert(os.Chtimes(input, old, old), qt.IsNil)
	c.Assert(check(), qt.IsTrue)
	newName := filepath.Join(path, "Input-0.go")
	c.Assert(os.Rename(input, newName), qt.IsNil)
	c.Assert(check(), qt.IsFalse)
	c.Assert(os.Rename(newName, input), qt.IsNil)
	c.Assert(check(), qt.IsTrue)
	extra := filepath.Join(path, "additional.go")
	write(t, extra, "package leaf\n")
	c.Assert(check(), qt.IsFalse)
	c.Assert(os.Remove(extra), qt.IsNil)
	c.Assert(check(), qt.IsTrue)
	c.Assert(os.Remove(input), qt.IsNil)
	c.Assert(check(), qt.IsFalse)
}

type changeDuringLeafCheck struct {
	context.Context
	change func()
	calls  int
}

func (c *changeDuringLeafCheck) Err() error {
	c.calls++
	if c.calls == 2 {
		c.change()
	}
	return c.Context.Err()
}

func TestSmallLeafBinding(t *testing.T) {
	c := qt.New(t)
	proof, root, snap, i := smallLeafFixture(t, 128, 2)
	tree := snap.reuseTree
	node := tree.nodes[tree.nodes[i].firstChild]
	file := tree.nodes[node.firstChild]
	fd := int(root.Fd())
	cutoff := time.Now().Add(-2 * time.Second)
	entry := snap.Entries[file.path]
	c.Assert(proof.matchLeafFile(fd, file.path[node.nameOffset:], entry, cutoff), qt.IsTrue)
	c.Assert(proof.matchLeafFile(fd, file.path[node.nameOffset:], entry, entry.Modified.Add(-time.Second)), qt.IsFalse)
	alias := filepath.Join(root.Name(), "alias")
	c.Assert(os.Symlink(node.path, alias), qt.IsNil)
	c.Assert(proof.matchLeafFile(fd, filepath.Join("alias", filepath.Base(file.path)), entry, cutoff), qt.IsFalse)
	c.Assert(os.Remove(alias), qt.IsNil)
	// Make this the only eligible directory regardless of APFS record order.
	for path, e := range snap.Entries {
		if e.Mode.IsDir() && path != node.path {
			e.ReuseIdentity = [reuseIdentitySize]byte{}
			snap.Entries[path] = e
		}
	}
	ctx := &changeDuringLeafCheck{Context: t.Context()}
	// The first Err checks the outer enumeration. The second runs
	// between the two leaf stats, before checking the first file.
	ctx.change = func() { write(t, filepath.Join(node.path, "added.go"), "package leaf\n") }
	c.Assert(proof.walkContents(ctx, fd, tree, snap.Entries, i, cutoff), qt.IsFalse)
	c.Assert(ctx.calls >= 2, qt.IsTrue)
}

func BenchmarkSmallLeafBulkProof(b *testing.B) {
	for _, n := range []int{1, 2, 4, 6} {
		p, f, s, i := smallLeafFixture(b, 128, n)
		ctx := b.Context()
		fd := int(f.Fd())
		cut := time.Now().Add(-2 * time.Second)
		b.Run(fmt.Sprintf("%d", n), func(b *testing.B) {
			for b.Loop() {
				clear(p.seen)
				if _, err := f.Seek(0, 0); err != nil {
					b.Fatal(err)
				}
				if !p.walkContents(ctx, fd, s.reuseTree, s.Entries, i, cut) {
					b.Fatal("bad walk")
				}
			}
		})
	}
}
