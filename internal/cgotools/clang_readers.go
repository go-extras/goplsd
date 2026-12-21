package cgotools

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Keep at most four Clang checks active. A worker can take the next
// independent input as soon as it finishes. Reserve room for one more
// full record before decoding it, so the queue and that record still
// represent at most four MiB of journal data.
const (
	maxClangReaders     = 4
	maxClangQueue       = 32
	clangQueueWatermark = (maxClangReaders - 1) * maxCompilerRecord
)

type clangReaders []compilerCall

func (b clangReaders) canAdd(c compilerCall, compiler []string, workDir string) bool {
	if runtime.GOOS != "darwin" || len(compiler) != 1 || filepath.Base(compiler[0]) != "clang" {
		return false
	}
	return b.independent(c, compiler, workDir)
}

func (b clangReaders) independent(c compilerCall, compiler []string, workDir string) bool {
	if c.Assembly != nil || c.Fortran != nil || len(c.Generated) != 0 {
		return false
	}
	if c.Link {
		// verifyLinkDriverPlan uses a private placeholder for each dry
		// run. It never restores the objects from this build directory.
		return c.DriverPlan && cgoLinkOutput(c.Args, workDir) >= 0
	}
	if c.Preprocessed == nil || c.Preprocessed.Status != 0 || !c.clangC(compiler) {
		return false
	}
	src := c.source()
	if src == "-" || c.namedSource(workDir) {
		return true
	}

	// cmd/cgo reserves each preamble and its stem together. Require
	// distinct numeric names even on case-insensitive filesystems.
	if filepath.Dir(src) != compilerPreambleDir(workDir) || src != filepath.Clean(src) {
		return false
	}
	n, ok := strings.CutPrefix(filepath.Base(src), "cgo-gcc-input-")
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(n, ".c")
	if !ok || id == "" || strings.Trim(id, "0123456789") != "" {
		return false
	}
	for _, other := range b {
		if other.source() == src {
			return false
		}
	}
	return true
}

func (b *clangReaders) run(ctx context.Context, compiler []string, workDir string) (bool, error) {
	if len(*b) == 0 {
		return true, nil
	}
	defer func() { clear(*b); *b = (*b)[:0] }()
	return runClangChecks(ctx, len(*b), func(i int) (bool, error) {
		return (*b)[i].currentSelection(ctx, compiler, workDir, nil)
	})
}

// Each generated action owns its restored directory until both reads
// finish. No batch is running while the serial path owns that directory.
// The driver only prints its plan. The preprocessor writes its dependency
// file in a separate scratch directory. Keep both checks and their order
// of failure, including when a worker is canceled.
func (c compilerCall) pairedClangReplay(compiler []string) bool {
	return runtime.GOOS == "darwin" && len(c.Generated) > 0 &&
		len(compiler) == 1 && filepath.Base(compiler[0]) == "clang" &&
		!c.Link && c.Assembly == nil && c.Fortran == nil &&
		c.Preprocessed != nil && c.Preprocessed.Status == 0 && c.clangC(compiler)
}

func (c compilerCall) readClangInputs(ctx context.Context, compiler []string, source, workDir string) ([]string, error) {
	plan := make(chan error, 1)
	go func() { plan <- c.verifyDriverPlan(ctx, compiler, source) }()
	inputs, err := c.compilerInputs(ctx, compiler, source, workDir)
	if planErr := <-plan; planErr != nil {
		return nil, planErr
	}
	if err != nil {
		return nil, err
	}
	return c.checkedInputs(inputs)
}

// runClangChecks joins every reader before returning. Results are owned
// by index so a faster worker cannot change the order of reported errors.
func runClangChecks(ctx context.Context, count int, check func(int) (bool, error)) (bool, error) {
	var wg sync.WaitGroup
	var ok [maxClangQueue]bool
	var errs [maxClangQueue]error
	jobs := make(chan int, count)
	for i := range count {
		jobs <- i
	}
	close(jobs)
	for range min(maxClangReaders, count) {
		wg.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				ok[i], errs[i] = check(i)
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for i := range count {
		if !ok[i] || errs[i] != nil {
			return false, errs[i]
		}
	}
	return true, nil
}
