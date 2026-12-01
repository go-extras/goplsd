package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkScanReuseGroupedShallowFiles(b *testing.B) {
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const roots, files = 128, 16
	options := Options{MaxFiles: roots * files, MaxBytes: roots * files * 1024, MaxRegistrations: 1}
	for i := range roots {
		path := filepath.Join(base, fmt.Sprintf("pkg-%03d", i))
		if err := os.Mkdir(path, 0o700); err != nil {
			b.Fatal(err)
		}
		for j := range files {
			name := filepath.Join(path, fmt.Sprintf("input-%03d.go", j))
			// #nosec G703 -- The benchmark owns the generated fixture directory.
			if err := os.WriteFile(name, []byte("package example\n"), 0o600); err != nil {
				b.Fatal(err)
			}
		}
		options.ShallowRoots = append(options.ShallowRoots, path)
	}
	options, err = Pin(options)
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil || len(previous.Entries) != roots*files || previous.reuseTree == nil {
		b.Fatalf("could not create fixture reuse plan: %v", err)
	}
	requireQualifiedReuse(b, previous)
	previous, err = ScanReuse(b.Context(), options, previous)
	if err != nil || len(previous.Entries) != roots*files || previous.reuseTree == nil {
		b.Fatalf("could not warm fixture with %d roots: %v", roots, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := ScanReuse(b.Context(), options, previous)
		if err != nil || snapshot.reuseTree != previous.reuseTree || snapshot.HashedBytes != 0 {
			b.Fatalf("scan hashed %d bytes and returned %v", snapshot.HashedBytes, err)
		}
	}
}
