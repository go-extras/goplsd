package watch

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func BenchmarkScanManySmallFiles(b *testing.B) {
	root := b.TempDir()
	const files = 512
	contents := bytes.Repeat([]byte{'x'}, 4096)
	for i := range files {
		path := filepath.Join(root, fmt.Sprintf("file-%03d.go", i))
		// #nosec G703 -- The generated input paths are confined to the benchmark's temporary directory.
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: files + 1, MaxBytes: files * int64(len(contents)), MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(options.MaxBytes)
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := Scan(b.Context(), options)
		if err != nil || snapshot.Bytes != options.MaxBytes {
			b.Fatalf("scan returned %d bytes and %v", snapshot.Bytes, err)
		}
	}
}

func BenchmarkScanManySmallFilesReuse(b *testing.B) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		b.Skip("content change identity is unavailable")
	}
	root := b.TempDir()
	const files = 512
	contents := bytes.Repeat([]byte{'x'}, 4096)
	for i := range files {
		path := filepath.Join(root, fmt.Sprintf("file-%03d.go", i))
		// #nosec G703 -- The generated input paths are confined to the benchmark's temporary directory.
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: files + 1, MaxBytes: files * int64(len(contents)), MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(options.MaxBytes)
	b.ReportAllocs()
	for b.Loop() {
		previous, err = ScanReuse(b.Context(), options, previous)
		if err != nil || previous.HashedBytes != 0 || previous.ReusedBytes != options.MaxBytes {
			b.Fatalf("scan hashed %d, reused %d, and returned %v", previous.HashedBytes, previous.ReusedBytes, err)
		}
	}
}

func BenchmarkScanManyShallowRoots(b *testing.B) {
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
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := Scan(b.Context(), options)
		if err != nil || len(snapshot.Entries) != roots {
			b.Fatalf("scan returned %d files and %v", len(snapshot.Entries), err)
		}
	}
}
