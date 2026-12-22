//go:build darwin || linux

package engine

import (
	"context"
	"crypto/sha256"
	"maps"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// A worker never forks more workers. The root owner joins the current
// batch before checking the parent, starting another batch or returning.
type sourceReaders struct {
	remaining int
	budget    *atomic.Int64
	children  [5]*sourceTree

	prefix    string
	inventory *sourceInventoryBudget
}

// The separate, optional checkout inventory has tighter limits than the
// metadata walk. Readers reserve entries and bytes before opening a file.
type sourceInventoryBudget struct {
	entries, bytes atomic.Int64
	workspace      bool
}

func (t *sourceTree) takeSource() bool {
	if t.budget != nil {
		return t.budget.Add(-1) >= 0
	}
	t.remaining--
	return t.remaining >= 0
}

type sourceBranch struct {
	name string
	stat unix.Stat_t
	sum  sourceDigest
}

// Keep the parent's descriptor open and its closing fence pending until all
// children return. Workers share the original entry limit, never their pages.
// Combine fixed-size subtree digests in enumeration order, independent of
// completion order. Each subtree starts with a checked directory binding.
func (t *sourceTree) visitBranches(ctx context.Context, fd, depth int, branches []sourceBranch) bool {
	scan, cancel := context.WithCancel(ctx)
	defer cancel()
	var budget, next atomic.Int64
	budget.Store(int64(t.remaining))
	var workers sync.WaitGroup
	count := min(len(branches), len(t.children))
	if runtime.GOOS == "linux" {
		// The checkout, SDK and module cache can all be walking at once.
		count = min(count, 3, max(1, runtime.GOMAXPROCS(0)/2))
	}
	for slot := range count {
		workers.Go(func() {
			// Each host finishes before we start the next. Reuse each
			// worker's scratch pages for the duration of this scan only.
			child := t.children[slot]
			if child == nil {
				child = &sourceTree{h: sha256.New(), guard: sha256.New(), moduleCache: t.moduleCache}
				t.children[slot] = child
			}
			child.top = t.top
			child.budget = &budget
			child.inventory = t.inventory
			child.files = nil
			if t.files != nil {
				child.files = make(sourceFiles)
			}
			for scan.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(branches)) {
					return
				}
				b := &branches[i]
				if child.files != nil {
					child.prefix = t.prefix + b.name + "/"
				}
				child.h.Reset()
				child.guard.Reset()
				if !child.walk(scan, fd, b.name, &b.stat, depth) {
					cancel()
					return
				}
				child.h.Sum(b.sum.inputs[:0])
				child.guard.Sum(b.sum.fence[:0])
			}
		})
	}
	workers.Wait()
	if scan.Err() != nil {
		return false
	}
	t.remaining = int(budget.Load())
	// Prefixes are disjoint. A partial set cannot authorize a sibling
	// checkout, even if its own contents match every other worker.
	for _, child := range t.children[:count] {
		if t.files == nil || child.files == nil {
			t.files = nil
			break
		}
		maps.Copy(t.files, child.files)
		child.files = nil
	}
	for i := range branches {
		t.buffer[0] = 2
		t.h.Write(t.buffer[:1])
		t.h.Write(branches[i].sum.inputs[:])
		t.guard.Write(branches[i].sum.fence[:])
	}
	return true
}
