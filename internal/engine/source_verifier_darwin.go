package engine

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/watch"
)

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && unix.ByteSliceToString(st.Fstypename[:]) == "apfs"
}

// Each level owns a page across recursive visits. Reuse it for siblings.
type sourceTraversal struct {
	remaining int
	pages     [maxSourceDepth][]byte
	budget    *atomic.Int64
	children  [5]*sourceTree
}

// Bulk enumeration needs only the descriptor. Avoid allocating an os.File
// and registering it with the runtime poller for each visited directory.
type sourceDescriptor int

func sourceHandle(fd int, _ string) sourceDescriptor { return sourceDescriptor(fd) }
func (d sourceDescriptor) Close() error              { return unix.Close(int(d)) }

func (t *sourceTree) read(ctx context.Context, _ sourceDescriptor, fd int, dir *unix.Stat_t, depth int) bool {
	if t.pages[depth] == nil {
		t.pages[depth] = make([]byte, 32<<10)
	}
	// Under a module host the packages of unrelated owners are independent.
	// The download tree has the same layout below cache/download.
	split := t.moduleCache && t.budget == nil && (depth == 1 && t.top[0] != "cache" ||
		depth == 3 && t.top == [2]string{"cache", "download"})
	var branches []sourceBranch
	ok := watch.VisitSourceDirectory(ctx, fd, t.pages[depth], func(name []byte, st unix.Stat_t) bool {
		if st.Dev != dir.Dev || !t.takeSource() {
			return false
		}
		t.write(name, &st, depth)
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			return true
		}
		if split {
			branches = append(branches, sourceBranch{name: string(name), stat: st})
			return true
		}
		return t.walk(ctx, fd, string(name), &st, depth+1)
	})
	return ok && (len(branches) == 0 || t.visitBranches(ctx, fd, depth+1, branches))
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
	for slot := range min(len(branches), len(t.children)) {
		workers.Go(func() {
			// Each host finishes before we start the next. Reuse each
			// worker's scratch pages for the duration of this scan only.
			child := t.children[slot]
			if child == nil {
				child = &sourceTree{h: sha256.New(), guard: sha256.New(), moduleCache: true}
				t.children[slot] = child
			}
			child.top = t.top
			child.budget = &budget
			for scan.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(branches)) {
					return
				}
				b := &branches[i]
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
	for i := range branches {
		t.buffer[0] = 2
		t.h.Write(t.buffer[:1])
		t.h.Write(branches[i].sum.inputs[:])
		t.guard.Write(branches[i].sum.fence[:])
	}
	return true
}
