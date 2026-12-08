package watch

import (
	"io"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	maximumRetainedCheckoutCursors  = 3072
	checkoutCursorDescriptorReserve = 1024
)

// Every parked or borrowed cursor keeps one slot until closed. Cursors are
// owned by a checkout observation and never shared across registrations.
var retainedCheckoutCursors atomic.Int64

type checkoutDirectoryCursors struct {
	mu    sync.Mutex
	files map[string]*os.File
	limit int64
}

func newCheckoutDirectoryCursors() *checkoutDirectoryCursors {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil || limit.Cur <= checkoutCursorDescriptorReserve {
		return nil
	}
	count := min(uint64(maximumRetainedCheckoutCursors), limit.Cur-checkoutCursorDescriptorReserve)
	return &checkoutDirectoryCursors{limit: int64(count), files: make(map[string]*os.File)} // #nosec G115 -- count is bounded above.
}

func (c *checkoutDirectoryCursors) take(parent *os.File, name, path string) (*os.File, fs.FileInfo) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	file := c.files[path]
	delete(c.files, path)
	c.mu.Unlock()
	if file == nil {
		return nil, nil
	}
	info, err := file.Stat()
	if err == nil && sameCheckoutCursorBinding(int(parent.Fd()), name, info) {
		if _, err := file.Seek(0, io.SeekStart); err == nil {
			return file, info
		}
	}
	_ = file.Close() //nolint:errcheck // Discard the cursor when it cannot be validated.
	retainedCheckoutCursors.Add(-1)
	return nil, nil
}

func sameCheckoutCursorBinding(parent int, name string, opened fs.FileInfo) bool {
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok || !opened.IsDir() {
		return false
	}
	var current unix.Stat_t
	// This binds the open vnode to its live name. getattrlistbulk separately
	// authorizes directory listing and search for the full attribute mask on
	// every call, including through a previously opened descriptor.
	return unix.Fstatat(parent, name, &current, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		current.Dev == stat.Dev && current.Ino == stat.Ino && current.Mode == stat.Mode &&
		current.Size == stat.Size && current.Mtim.Sec == stat.Mtimespec.Sec && current.Mtim.Nsec == stat.Mtimespec.Nsec
}

func (c *checkoutDirectoryCursors) retain(path string, file *os.File, borrowed bool) bool {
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
	if c.files[path] != nil {
		c.mu.Unlock()
		if !borrowed {
			retainedCheckoutCursors.Add(-1)
		}
		return false
	}
	c.files[path] = file
	c.mu.Unlock()
	return true
}

func (c *checkoutDirectoryCursors) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for path, file := range c.files {
		_ = file.Close() //nolint:errcheck // The drained observation cannot reuse a closed cursor.
		delete(c.files, path)
		retainedCheckoutCursors.Add(-1)
	}
}
