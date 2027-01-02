package sourceview

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/go-extras/goplsd/internal/watch"
)

// ReadAhead is a tool for goplsd itself. It has no answer, but it reads the
// files for the next questions of the same reading.
const ReadAhead = "read_ahead"

// maxSharedBytes bounds the source files that all readings keep. The others are
// read again for each question.
const maxSharedBytes = 192 << 20

var sharedBytes atomic.Int64

// A reading shares the source files between the questions of one request. All
// of them would otherwise list and read the same files at the same time. The
// answers show each file as it was when the first question read it.
type reading struct {
	mu    sync.Mutex
	trees map[string]*sharedTree // nil after the owner has released the files
	kept  int64
}

// sharedTree has the files of one project.
type sharedTree struct {
	lock        chan struct{} // for the fields below, with a wait that can end
	tree        *watch.GoTree
	contents    map[string]*sharedFile
	nextReverse bool
}

type sharedFile struct {
	mu      sync.Mutex
	kept    bool
	content []byte
	err     error
}

type readingKey struct{}

func readingOf(ctx context.Context) *reading {
	if r, ok := ctx.Value(readingKey{}).(*reading); ok {
		return r
	}
	return nil
}

// WithReading shares the file lists and contents of one request. The caller
// must join all readers, including speculative reads, before calling end.
func WithReading(ctx context.Context) (_ context.Context, end func()) {
	if readingOf(ctx) != nil {
		return ctx, func() {}
	}
	r := &reading{trees: make(map[string]*sharedTree)}
	return context.WithValue(ctx, readingKey{}, r), r.close
}

func (r *reading) close() {
	r.mu.Lock()
	trees, kept := r.trees, r.kept
	r.trees, r.kept = nil, 0
	r.mu.Unlock()
	for _, tree := range trees {
		if tree.tree != nil {
			_ = tree.tree.Close() //nolint:errcheck // All answers and reads are complete.
		}
	}
	sharedBytes.Add(-kept)
}

// files lists the files once for all questions with the same scope.
func (r *reading) files(ctx context.Context, options watch.Options) (*sources, error) {
	scope := fmt.Sprintf("%q %q %q %q %d", options.FilterRoot, options.Roots, options.Filters, options.ExcludedRoots, options.MaxFiles)
	shared := r.tree(scope)
	if shared == nil {
		return listFiles(ctx, options)
	}
	select {
	case shared.lock <- struct{}{}:
		defer func() { <-shared.lock }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if shared.tree == nil {
		tree, err := watch.ListGoFiles(ctx, options)
		if err != nil {
			return nil, err // The next question can have more time.
		}
		shared.tree, shared.contents = tree, make(map[string]*sharedFile, len(tree.Files))
		files := make([]sharedFile, len(tree.Files))
		for i, file := range tree.Files {
			shared.contents[file.Path] = &files[i]
		}
	}
	// The service admits two source answers at once. Starting at opposite
	// ends lets both read instead of waiting on the same file at every step.
	reverse := shared.nextReverse
	shared.nextReverse = !reverse
	// Only the reading closes the directories.
	return &sources{
		GoTree: &watch.GoTree{Files: shared.tree.Files}, large: make(map[string]bool),
		contents: shared.contents, reading: r, reverse: reverse,
	}, nil
}

// tree returns nil after the end of the request.
func (r *reading) tree(scope string) *sharedTree {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trees == nil {
		return nil
	}
	if r.trees[scope] == nil {
		r.trees[scope] = &sharedTree{lock: make(chan struct{}, 1)}
	}
	return r.trees[scope]
}

// read reads a file for the first question and keeps it for the others.
func (r *reading) read(ctx context.Context, shared *sharedFile, file watch.GoFile) ([]byte, error) {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.kept {
		return shared.content, shared.err
	}
	content, err := file.Read(ctx)
	// ReadFile returns the bytes of a buffer. Charge the allocation, including
	// any space beyond the last byte, for as long as we retain it.
	if ctx.Err() == nil && r.keep(int64(cap(content))) {
		shared.kept, shared.content, shared.err = true, content, err
	}
	return content, err
}

func (r *reading) keep(size int64) bool {
	if sharedBytes.Add(size) > maxSharedBytes {
		sharedBytes.Add(-size)
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kept += size
	return true
}

func (v *View) readAhead(ctx context.Context) error {
	tree, err := v.files(ctx)
	if err != nil {
		return err
	}
	return errors.Join(tree.each(ctx, func(watch.GoFile, []byte) {}), tree.Close())
}
