package cgotools

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// A compiler record is bounded to 1 MiB. Keep at most four pending
// records, with a private preprocessor output directory for each call.
// Only the caller writes the map of file inputs and it checks them
// after all batches and serial replays have finished.
const maxClangReaders = 4

type clangReaders []compilerCall

func (b clangReaders) canAdd(c compilerCall, compiler []string, workDir string) bool {
	if runtime.GOOS != "darwin" || len(compiler) != 1 || filepath.Base(compiler[0]) != "clang" {
		return false
	}
	return b.independent(c, compiler, workDir)
}

func (b clangReaders) independent(c compilerCall, compiler []string, workDir string) bool {
	// Generated inputs restore entire go-build directories. Leave those
	// actions, link plans, object replays and failed probes on the serial path.
	if c.Link || c.Assembly != nil || c.Fortran != nil || len(c.Generated) != 0 ||
		c.Preprocessed == nil || c.Preprocessed.Status != 0 || !c.clangC(compiler) {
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
	var wg sync.WaitGroup
	var ok [maxClangReaders]bool
	var errs [maxClangReaders]error
	for i, call := range *b {
		wg.Go(func() {
			// Only Fortran replays can discover additional tracked files.
			ok[i], errs[i] = call.currentSelection(ctx, compiler, workDir, nil)
		})
	}
	wg.Wait()
	for i := range *b {
		if !ok[i] || errs[i] != nil {
			return false, errs[i]
		}
	}
	return ctx.Err() == nil, ctx.Err()
}
