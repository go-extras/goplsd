package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func BenchmarkScanExistingWorktreesReuse(b *testing.B) {
	paths := filepath.SplitList(os.Getenv("GOPLSD_WATCH_BENCH_WORKTREES"))
	if len(paths) == 0 {
		b.Skip("GOPLSD_WATCH_BENCH_WORKTREES is not set")
	}
	type prepared struct {
		options Options
		prior   Snapshot
	}
	roots := make([]prepared, len(paths))
	for n, path := range paths {
		options, err := Pin(Options{Roots: []string{path}, MaxFiles: 100_000, MaxBytes: 2 << 30, MaxRegistrations: 1})
		if err != nil {
			b.Fatal(err)
		}
		previous, err := Scan(b.Context(), options)
		if err != nil {
			b.Fatal(err)
		}
		requireQualifiedReuse(b, previous)
		if previous.reuseTree == nil {
			b.Fatal("fixture did not qualify for a reuse manifest")
		}
		roots[n] = prepared{options: options, prior: previous}
	}
	check := func(ctx context.Context, item prepared) error {
		snapshot, err := ScanReuse(ctx, item.options, item.prior)
		if err != nil {
			return err
		}
		if snapshot.Revision != item.prior.Revision || snapshot.HashedBytes != 0 {
			return fmt.Errorf("scan hashed %d bytes or changed the retained revision", snapshot.HashedBytes)
		}
		return nil
	}
	b.ReportAllocs()
	results := make([]error, len(roots))
	for b.Loop() {
		var group sync.WaitGroup
		for index, root := range roots {
			group.Go(func() { results[index] = check(b.Context(), root) })
		}
		group.Wait()
		for _, err := range results {
			if err != nil {
				b.Fatal(err)
			}
		}
	}
}
