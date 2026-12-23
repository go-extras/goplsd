package watch

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/gitindex"
)

func equivalentBenchmarkRoots(b *testing.B) (string, string) {
	b.Helper()
	from, to := os.Getenv("GOPLSD_EQUIVALENT_FROM"), os.Getenv("GOPLSD_EQUIVALENT_TO")
	if from == "" || to == "" {
		b.Skip("GOPLSD_EQUIVALENT_FROM and GOPLSD_EQUIVALENT_TO are required")
	}
	return from, to
}

func equivalentBenchmarkOptions(root string) Options {
	return Options{Roots: []string{root}, MaxFiles: 100_000, MaxBytes: 512 << 20, MaxRegistrations: 128}
}

func BenchmarkFullCheckoutSeed(b *testing.B) {
	_, root := equivalentBenchmarkRoots(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		snapshot, err := Scan(b.Context(), equivalentBenchmarkOptions(root))
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(snapshot.HashedBytes), "hashed-B/op")
	}
}

func BenchmarkEquivalentCheckoutSeed(b *testing.B) {
	from, to := equivalentBenchmarkRoots(b)
	baseline, err := Scan(b.Context(), equivalentBenchmarkOptions(from))
	if err != nil {
		b.Fatal(err)
	}
	oracle, err := Scan(b.Context(), equivalentBenchmarkOptions(to))
	if err != nil {
		b.Fatal(err)
	}
	seeded, err := scanEquivalentCheckout(b.Context(), equivalentBenchmarkOptions(to), baseline, from, to)
	if err != nil || seeded.Revision != oracle.Revision || !maps.Equal(seeded.Entries, oracle.Entries) {
		b.Fatalf("equivalent snapshot differs from full scan: revision=%t entries=%t error=%v",
			seeded.Revision == oracle.Revision, maps.Equal(seeded.Entries, oracle.Entries), err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		snapshot, err := scanEquivalentCheckout(b.Context(), equivalentBenchmarkOptions(to), baseline, from, to)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(snapshot.HashedBytes), "hashed-B/op")
	}
}

func BenchmarkGitEquivalentCheckoutSeed(b *testing.B) {
	if !equivalentNativeSupported() {
		b.Skip("native equivalent checkout verification is unavailable")
	}
	from, to := equivalentBenchmarkRoots(b)
	baseline, err := Scan(b.Context(), equivalentBenchmarkOptions(from))
	if err != nil {
		b.Fatal(err)
	}
	oracle, err := Scan(b.Context(), equivalentBenchmarkOptions(to))
	if err != nil {
		b.Fatal(err)
	}
	indexPath := func(root string) string {
		// #nosec G304 -- root is an explicitly selected benchmark fixture.
		marker, readErr := os.ReadFile(filepath.Join(root, ".git"))
		if readErr != nil {
			b.Fatal(readErr)
		}
		gitDirectory, found := strings.CutPrefix(strings.TrimSuffix(string(marker), "\n"), "gitdir: ")
		if !found || !filepath.IsAbs(gitDirectory) {
			b.Fatalf("unsupported Git marker for %s", root)
		}
		return filepath.Join(gitDirectory, "index")
	}
	fromIndex, toIndex := indexPath(from), indexPath(to)
	seeded, eligible, err := ScanGitEquivalentCheckout(b.Context(), equivalentBenchmarkOptions(to), baseline, from, to, fromIndex, toIndex)
	if err != nil || !eligible || seeded.Revision != oracle.Revision || !maps.Equal(seeded.Entries, oracle.Entries) {
		b.Fatalf("Git-equivalent snapshot differs from full scan: eligible=%t revision=%t entries=%t error=%v",
			eligible, seeded.Revision == oracle.Revision, maps.Equal(seeded.Entries, oracle.Entries), err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		snapshot, eligible, err := ScanGitEquivalentCheckout(b.Context(), equivalentBenchmarkOptions(to), baseline, from, to, fromIndex, toIndex)
		if err != nil || !eligible {
			b.Fatalf("Git-equivalent scan eligibility=%t error=%v", eligible, err)
		}
		b.ReportMetric(float64(snapshot.HashedBytes), "hashed-B/op")
	}
}

func TestEquivalentCheckoutReusesStableContentAndRereadsYoungFile(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	old := time.Now().Add(-time.Hour)
	const files = 32
	const bytesPerFile = 128 << 10
	for index := range files {
		name := fmt.Sprintf("package-%02d/source.go", index)
		contents := make([]byte, bytesPerFile)
		copy(contents, fmt.Appendf(nil, "package package%02d\n", index))
		for _, root := range []string{from, to} {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, old.Add(time.Duration(index)*time.Second), old.Add(time.Duration(index)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	options := func(root string) Options {
		return Options{Roots: []string{root}, MaxFiles: 1024, MaxBytes: 16 << 20, MaxRegistrations: 1}
	}
	baseline, err := Scan(t.Context(), options(from))
	if err != nil {
		t.Fatal(err)
	}
	seeded, err := scanEquivalentCheckout(t.Context(), options(to), baseline, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if seeded.HashedBytes != 0 || seeded.ReusedBytes != files*bytesPerFile {
		t.Fatalf("equivalent scan hashed %d and reused %d bytes", seeded.HashedBytes, seeded.ReusedBytes)
	}
	for index := range files {
		name := fmt.Sprintf("package-%02d/source.go", index)
		left, right := baseline.Entries[filepath.Join(from, name)], seeded.Entries[filepath.Join(to, name)]
		if left.Digest != right.Digest || left.Size != right.Size || left.Mode != right.Mode {
			t.Fatalf("equivalent fingerprint differs for %s", name)
		}
	}

	youngPath := filepath.Join(to, "package-00", "source.go")
	young := make([]byte, bytesPerFile)
	copy(young, "package changed0\n")
	if err := os.WriteFile(youngPath, young, 0o600); err != nil {
		t.Fatal(err)
	}
	youngTime := time.Now().Add(time.Hour)
	if err := os.Chtimes(youngPath, youngTime, youngTime); err != nil {
		t.Fatal(err)
	}
	changed, err := scanEquivalentCheckout(t.Context(), options(to), baseline, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if changed.HashedBytes != bytesPerFile || changed.Entries[youngPath].Digest != sha256.Sum256(young) {
		t.Fatalf("young file was not reread: hashed=%d", changed.HashedBytes)
	}
}

func TestSnapshotMatchesIndexRejectsYoungSource(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.go")
	modified := time.Now().Add(time.Hour)
	snapshot := Snapshot{Entries: map[string]Fingerprint{path: {
		Size: 10, Mode: 0o600, Modified: modified,
	}}}
	index := gitindex.Index{Entries: []gitindex.Entry{{
		Path: "source.go", Size: 10, Mode: 0o100644, Modified: modified,
	}}}
	if snapshotMatchesIndex(snapshot, root, index) {
		t.Fatal("young source fingerprint was accepted")
	}
}

// The main checkout often has an untracked .claude or .idea directory that a
// new worktree lacks. The worktree can still take over its content.
func TestEquivalentCheckoutMayLackAHiddenDirectory(t *testing.T) {
	c := qt.New(t)
	from, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	to, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	old := time.Now().Add(-time.Hour)
	for _, root := range []string{from, to} {
		for index := range minimumParallelReuseEntries {
			path := filepath.Join(root, "pkg", fmt.Sprintf("file-%03d.go", index))
			writeTree(t, root, fmt.Sprintf("pkg/file-%03d.go", index))
			c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		}
	}
	writeTree(t, from, ".claude/worktrees/agent/main.go")
	options := func(root string) Options {
		return Options{Roots: []string{root}, FilterRoot: root, Filters: nodeModulesFilters, MaxFiles: 4096, MaxBytes: 16 << 20, MaxRegistrations: 1}
	}
	baseline, err := Scan(t.Context(), options(from))
	c.Assert(err, qt.IsNil)
	check := func() {
		t.Helper()
		seeded, err := scanEquivalentCheckout(t.Context(), options(to), baseline, from, to)
		c.Assert(err, qt.IsNil)
		c.Assert(seeded.HashedBytes, qt.Equals, int64(0))
		complete, err := Scan(t.Context(), options(to))
		c.Assert(err, qt.IsNil)
		c.Assert(seeded.Revision, qt.Equals, complete.Revision)
		if equivalentNativeSupported() {
			_, supported, err := scanEquivalentNative(t.Context(), options(to), baseline, from, to, nil)
			c.Assert(err, qt.IsNil)
			c.Assert(supported, qt.IsTrue)
		}
	}
	check()
	writeTree(t, to, ".claude/settings.json")
	check()
}
