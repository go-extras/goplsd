package watch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	requireQualifiedReuse(b, previous)
	b.SetBytes(options.MaxBytes)
	b.ReportAllocs()
	for b.Loop() {
		previous, err = ScanReuse(b.Context(), options, previous)
		if err != nil || previous.HashedBytes != 0 || previous.ReusedBytes != options.MaxBytes {
			b.Fatalf("scan hashed %d, reused %d, and returned %v", previous.HashedBytes, previous.ReusedBytes, err)
		}
	}
}

func BenchmarkSnapshotJournalCurrent(b *testing.B) {
	if runtime.GOOS != "linux" {
		b.Skip("snapshot journal is Linux-only")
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
	options := Options{Roots: []string{root}, MaxFiles: files + 1, MaxBytes: files * int64(len(contents)), MaxRegistrations: 1}
	_, journal, err := ScanTracked(b.Context(), options, Snapshot{})
	if err != nil {
		b.Fatal(err)
	}
	if journal == nil {
		b.Skip("filesystem does not support the snapshot journal")
	}
	b.Cleanup(func() {
		if err := journal.Close(); err != nil {
			b.Error(err)
		}
	})
	b.SetBytes(options.MaxBytes)
	b.ReportAllocs()
	for b.Loop() {
		current, err := journal.Current(b.Context())
		if err != nil || !current {
			b.Fatalf("journal is current=%v: %v", current, err)
		}
	}
}

func BenchmarkScanTrackedManySmallFiles(b *testing.B) {
	if runtime.GOOS != "linux" {
		b.Skip("snapshot journal is Linux-only")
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
	options := Options{Roots: []string{root}, MaxFiles: files + 1, MaxBytes: files * int64(len(contents)), MaxRegistrations: 1}
	previous, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	_, probe, err := ScanTracked(b.Context(), options, previous)
	if err != nil {
		b.Fatal(err)
	}
	if probe == nil {
		b.Skip("filesystem does not retain a snapshot journal")
	}
	if err := probe.Close(); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(options.MaxBytes)
	b.ReportAllocs()
	for b.Loop() {
		_, journal, err := ScanTracked(b.Context(), options, previous)
		if err != nil || journal == nil {
			b.Fatalf("tracked scan returned a journal=%v: %v", journal != nil, err)
		}
		if err := journal.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkScanExistingTreeReuse measures a caller-supplied, owned checkout.
// It is skipped during ordinary test runs and never selects a developer tree
// implicitly.
func BenchmarkScanExistingTreeReuse(b *testing.B) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	entries := len(previous.Entries)
	aliases := 0
	if previous.HasAliases {
		aliases = 1
	}
	zeroIdentities := 0
	for _, entry := range previous.Entries {
		if entry.Mode.IsRegular() && entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
			zeroIdentities++
		}
	}
	if zeroIdentities != 0 {
		b.Skipf("fixture has %d regular files without qualified change identities", zeroIdentities)
	}
	var frontierCount, prefixCount int
	var largest int32
	var directories, bulkDirectories, bulkChildren int
	if previous.reuseTree != nil {
		frontier, prefixes := manifestFrontier(previous.reuseTree, min(runtime.GOMAXPROCS(0), maximumParallelReuseWorkers)*4)
		for _, index := range frontier {
			largest = max(largest, previous.reuseTree.nodes[index].subtreeSize)
		}
		frontierCount, prefixCount = len(frontier), len(prefixes)
		for index, node := range previous.reuseTree.nodes {
			if !previous.Entries[node.path].Mode.IsDir() {
				continue
			}
			directories++
			if new(bulkDirectoryProof).canMatchDeep(previous.reuseTree, index) {
				bulkDirectories++
				bulkChildren += int(node.childCount)
			}
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		previous, err = ScanReuse(b.Context(), options, previous)
		if err != nil || previous.HashedBytes != 0 {
			b.Fatalf("scan hashed %d bytes and returned %v", previous.HashedBytes, err)
		}
	}
	b.ReportMetric(float64(entries), "entries")
	b.ReportMetric(float64(aliases), "aliases")
	b.ReportMetric(float64(frontierCount), "frontier")
	b.ReportMetric(float64(prefixCount), "prefixes")
	b.ReportMetric(float64(largest), "largest-subtree")
	b.ReportMetric(float64(zeroIdentities), "zero-identities")
	b.ReportMetric(float64(directories), "directories")
	b.ReportMetric(float64(bulkDirectories), "bulk-directories")
	b.ReportMetric(float64(bulkChildren), "bulk-children")
}

func BenchmarkReuseRevisionExistingTree(b *testing.B) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	requireQualifiedReuse(b, previous)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if revision := reuseRevision(nil, previous.reuseTree, previous.Entries); revision != previous.Revision {
			b.Fatalf("revision changed from %q to %q", previous.Revision, revision)
		}
	}
	b.ReportMetric(float64(len(previous.Entries)), "entries")
}

func BenchmarkScanExistingTreeReuseCohort(b *testing.B) {
	raw := os.Getenv("GOPLSD_WATCH_BENCH_ROOTS")
	if raw == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOTS is not set")
	}
	roots := filepath.SplitList(raw)
	options := make([]Options, len(roots))
	previous := make([]Snapshot, len(roots))
	for index, root := range roots {
		var err error
		options[index], err = Pin(Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
		if err != nil {
			b.Fatal(err)
		}
		previous[index], err = Scan(b.Context(), options[index])
		if err != nil {
			b.Fatal(err)
		}
		requireQualifiedReuse(b, previous[index])
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var group sync.WaitGroup
		group.Add(len(roots))
		errs := make(chan error, len(roots))
		for index := range roots {
			go func() {
				defer group.Done()
				next, err := ScanReuse(b.Context(), options[index], previous[index])
				if err == nil && next.HashedBytes != 0 {
					err = fmt.Errorf("scan %d hashed %d bytes", index, next.HashedBytes)
				}
				if err == nil {
					previous[index] = next
				} else {
					errs <- err
				}
			}()
		}
		group.Wait()
		close(errs)
		if err := <-errs; err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(len(roots)), "scans/op")
}

func BenchmarkScanExistingTreeCold(b *testing.B) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := Scan(b.Context(), options)
		if err != nil || len(snapshot.Entries) == 0 {
			b.Fatalf("scan returned %d entries and %v", len(snapshot.Entries), err)
		}
	}
}

func BenchmarkSnapshotObservationExistingTree(b *testing.B) {
	if runtime.GOOS != "linux" {
		b.Skip("snapshot journal is Linux-only")
	}
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options, err := Pin(Options{Roots: []string{root}, IdentityRoots: []string{root}, FilterRoot: root,
		MaxFiles: 100_000, MaxBytes: 512 << 20, MaxRegistrations: 8})
	if err != nil {
		b.Fatal(err)
	}
	initial, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	var scans atomic.Int64
	observation := NewSnapshotObservation(options, initial, func(Snapshot) { scans.Add(1) })
	b.Cleanup(observation.Close)
	if _, err := observation.Observe(b.Context()); err != nil {
		b.Fatal(err)
	}
	if _, err := observation.Observe(b.Context()); err != nil {
		b.Fatal(err)
	}
	if scans.Load() != 1 {
		b.Skip("filesystem or checkout topology does not support a retained snapshot journal")
	}
	query := os.Getenv("GOPLSD_WATCH_BENCH_QUERY")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if query != "" {
			if _, err := filepath.EvalSymlinks(query); err != nil {
				b.Fatal(err)
			}
			// Model a harness or agent validating one returned source file
			// between semantic requests.
			// #nosec G304 G703 -- The benchmark operator explicitly selects the source file to model a returned semantic result.
			if _, err := os.ReadFile(query); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := observation.Observe(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if scans.Load() != 1 {
		b.Fatalf("warm observations performed %d complete scans, want one including setup", scans.Load())
	}
	b.ReportMetric(float64(scans.Load()), "scans")
}

func BenchmarkScanExistingTreeChanged(b *testing.B) {
	benchmarkChangedFile(b, ScanReuse, false)
}

// BenchmarkScanExistingTreeChangedGoSource times the production checkout
// verifier on a saved Go file in the caller-supplied disposable checkout.
func BenchmarkScanExistingTreeChangedGoSource(b *testing.B) {
	benchmarkChangedFile(b, ScanIndexedCheckout, true)
}

func benchmarkChangedFile(b *testing.B, scan func(context.Context, Options, Snapshot) (Snapshot, error), goSource bool) {
	root := os.Getenv("GOPLSD_WATCH_BENCH_ROOT")
	if root == "" {
		b.Skip("GOPLSD_WATCH_BENCH_ROOT is not set")
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
	if err != nil {
		b.Fatal(err)
	}
	previous, err := Scan(b.Context(), options)
	if err != nil {
		b.Fatal(err)
	}
	requireQualifiedReuse(b, previous)
	var target string
	for path, entry := range previous.Entries {
		if goSource && filepath.Ext(path) != ".go" {
			continue
		}
		if entry.Mode.IsRegular() && entry.Size != 0 && (target == "" || path < target) {
			target = path
		}
	}
	if target == "" {
		b.Fatal("fixture has no non-empty regular file")
	}
	// #nosec G304 -- target is selected from the benchmark-owned root above.
	original, err := os.ReadFile(target)
	if err != nil {
		b.Fatal(err)
	}
	changed := append([]byte(nil), original...)
	changed[len(changed)-1] ^= 1
	info, err := os.Stat(target)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		// #nosec G703 -- target is selected from the benchmark-owned root above.
		if err := os.WriteFile(target, original, info.Mode()); err != nil {
			b.Errorf("restore benchmark input: %v", err)
		}
		if err := os.Chtimes(target, time.Now(), info.ModTime()); err != nil {
			b.Errorf("restore benchmark timestamp: %v", err)
		}
	})
	digests := [2][sha256.Size]byte{sha256.Sum256(changed), sha256.Sum256(original)}
	b.ReportAllocs()
	iteration := 0
	for b.Loop() {
		b.StopTimer()
		contents := original
		if iteration%2 == 0 {
			contents = changed
		}
		// #nosec G703 -- target is selected from the benchmark-owned root above.
		if err := os.WriteFile(target, contents, info.Mode()); err != nil {
			b.Fatal(err)
		}
		expected := digests[iteration%2]
		iteration++
		b.StartTimer()
		previous, err = scan(b.Context(), options, previous)
		if err != nil || previous.HashedBytes != int64(len(contents)) || previous.Entries[target].Digest != expected {
			b.Fatalf("scan hashed %d bytes and returned %v", previous.HashedBytes, err)
		}
	}
}

func requireQualifiedReuse(b *testing.B, snapshot Snapshot) {
	b.Helper()
	for path, entry := range snapshot.Entries {
		if entry.Mode.IsRegular() && entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
			b.Skipf("fixture file %q has no qualified change identity", path)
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
