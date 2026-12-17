package watch

import (
	"io"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const (
	// macOS copies the broker's descriptor table on each SDK launch.
	// Balance saved openat calls against that cost across all worktrees.
	maximumRetainedCheckoutCursors  = 512
	checkoutCursorDescriptorReserve = 1024
)

// Every parked or borrowed cursor keeps one slot until closed. Cursors are
// owned by a checkout observation and never shared across registrations.
var retainedCheckoutCursors atomic.Int64

type checkoutDirectoryCursors struct {
	mu    sync.Mutex
	files map[string]checkoutDirectoryCursor
	limit int64
}

type checkoutDirectoryCursor struct {
	file   *os.File
	opened fs.FileInfo
}

func newCheckoutDirectoryCursors() *checkoutDirectoryCursors {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil || limit.Cur <= checkoutCursorDescriptorReserve {
		return nil
	}
	count := min(uint64(maximumRetainedCheckoutCursors), limit.Cur-checkoutCursorDescriptorReserve)
	return &checkoutDirectoryCursors{limit: int64(count), files: make(map[string]checkoutDirectoryCursor)} // #nosec G115 -- count is bounded above.
}

func (c *checkoutDirectoryCursors) take(path string) (*os.File, fs.FileInfo) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	cursor := c.files[path]
	delete(c.files, path)
	c.mu.Unlock()
	if cursor.file == nil {
		return nil, nil
	}
	if _, err := cursor.file.Seek(0, io.SeekStart); err == nil {
		return cursor.file, cursor.opened
	}
	_ = cursor.file.Close() //nolint:errcheck // Discard the cursor when it cannot be rewound.
	retainedCheckoutCursors.Add(-1)
	return nil, nil
}

func (c *checkoutDirectoryCursors) retain(path string, file *os.File, opened fs.FileInfo, borrowed bool) bool {
	if c == nil {
		return false
	}
	if !borrowed {
		for {
			count := retainedCheckoutCursors.Load()
			if count >= c.limit {
				return false
			}
			if retainedCheckoutCursors.CompareAndSwap(count, count+1) {
				break
			}
		}
	}
	c.mu.Lock()
	if c.files[path].file != nil {
		c.mu.Unlock()
		if !borrowed {
			retainedCheckoutCursors.Add(-1)
		}
		return false
	}
	c.files[path] = checkoutDirectoryCursor{file: file, opened: opened}
	c.mu.Unlock()
	return true
}

func (c *checkoutDirectoryCursors) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for path, cursor := range c.files {
		_ = cursor.file.Close() //nolint:errcheck // Discard the parked cursor even if close fails.
		delete(c.files, path)
		retainedCheckoutCursors.Add(-1)
	}
}
