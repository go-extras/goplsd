package watch

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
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
