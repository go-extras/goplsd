package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestRetainedShallowAccessFenceRejectsLostListPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user")
	}
	c := qt.New(t)
	base := parallelReuseTempDir(t)
	roots := make([]string, 4)
	for i := range roots {
		roots[i] = filepath.Join(base, fmt.Sprint(i))
		c.Assert(os.Mkdir(roots[i], 0o700), qt.IsNil)
	}
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(roots[0], fmt.Sprintf("%d.go", i)), "package p\n")
	}
	options, err := Pin(Options{ShallowRoots: roots, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	first, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	seeded, reused, err := reuseUnchangedSnapshot(t.Context(), options, first)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Assert(seeded.reuseTree.shallow[3].membership != (shallowDirectoryState{}), qt.IsTrue)
	c.Assert(os.Chmod(roots[3], 0o300), qt.IsNil)
	t.Cleanup(func() { c.Check(os.Chmod(roots[3], 0o700), qt.IsNil) })
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, seeded)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsFalse)
	_, err = ScanReuse(t.Context(), options, seeded)
	c.Assert(err, qt.IsNotNil)
}

func BenchmarkRetainedShallowGenerations(b *testing.B) {
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const directories = 512
	var roots []string
	for packageNum := range directories {
		root := filepath.Join(base, fmt.Sprintf("module-%02d", packageNum/32), fmt.Sprintf("package-%03d", packageNum))
		if err := os.MkdirAll(root, 0o700); err != nil {
			b.Fatal(err)
		}
		roots = append(roots, root)
		for fileNum := range 12 {
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("input-%02d.go", fileNum)), []byte("package p\n"), 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	options, err := Pin(Options{ShallowRoots: roots, MaxFiles: directories * 13, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	first, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	seeded, reused, err := reuseUnchangedSnapshot(b.Context(), options, first)
	if err != nil || !reused || seeded.reuseTree.shallow[0].membership == (shallowDirectoryState{}) {
		b.Fatalf("shallow generation proof could not be seeded: %v", err)
	}
	b.ReportAllocs()
	for b.Loop() {
		next, reused, err := reuseUnchangedSnapshot(b.Context(), options, seeded)
		if err != nil || !reused || next.Revision != first.Revision || next.HashedBytes != 0 {
			b.Fatalf("unchanged APFS manifest did not reuse: %v", err)
		}
	}
}
