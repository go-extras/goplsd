package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkScanReuseSeededShallowRoots(b *testing.B) {
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const roots = 512
	base = filepath.Join(base, "cache", "module", "example.com", "library@v1.0.0", "internal")
	options := Options{MaxFiles: roots, MaxBytes: roots * 1024, MaxRegistrations: 1}
	for i := range roots {
		path := filepath.Join(base, fmt.Sprintf("pkg-%03d", i))
		if err := os.MkdirAll(path, 0o700); err != nil {
			b.Fatal(err)
		}
		// #nosec G703 -- The benchmark owns the generated fixture directory.
		if err := os.WriteFile(filepath.Join(path, "file.go"), []byte("package example\n"), 0o600); err != nil {
			b.Fatal(err)
		}
		options.ShallowRoots = append(options.ShallowRoots, path)
	}
	options, err = Pin(options)
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil || previous.reuseTree == nil {
		b.Fatalf("could not create fixture reuse plan: %v", err)
	}
	previous, err = ScanReuse(b.Context(), options, previous)
	if err != nil || len(previous.Entries) != roots || previous.reuseTree == nil {
		b.Fatalf("could not warm fixture with %d roots: %v", roots, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := ScanReuse(b.Context(), options, previous)
		if err != nil || len(snapshot.Entries) != roots || snapshot.reuseTree != previous.reuseTree {
			b.Fatalf("scan returned %d files and %v", len(snapshot.Entries), err)
		}
	}
}
