//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// directoryGroup is the process's one inotify instance for the directories
// of snapshot journals. The kernel limits watches per user, by default to a
// number that depends on the memory of the host, and the journals of sibling
// worktrees watch largely the same SDK and module cache directories. A
// directory therefore costs one watch however many journals track it. Every
// event reaches each journal that tracks its directory; an overflow reaches
// all of them.
//
// The kernel also limits the queue of an instance and replaces what does not
// fit with one overflow event, so the group reads its queue whenever it
// becomes readable instead of only when a journal checks it. Every read
// happens under the group mutex, so a check, which reads the rest of the
// queue first, never misses an event already read.
type directoryGroup struct {
	mu sync.Mutex
	fd int
	// file owns fd and lets the reader wait in the runtime poller. Closing
	// the group cancels the reader with stop and then closes file, which ends
	// its wait; done closes when the reader has returned.
	file     *os.File
	stop     context.CancelFunc
	done     chan struct{}
	watching map[int32]map[*directoryWatches]struct{}
	members  map[*directoryWatches]struct{}
	// retired is set before fd closes. A journal can outlive the group, but
	// must never use its fd again.
	retired bool
	buffer  [64 << 10]byte
}

// directoryEvent is one queued event of a watched directory.
type directoryEvent struct {
	watch int32
	mask  uint32
	name  string
}

// directoryEventLimit bounds the events kept for a journal that nobody
// checks. Almost every event invalidates a journal, so a longer queue would
// only delay the same answer.
const directoryEventLimit = 1024

// directoryWatches holds the directories of one journal. The group mutex
// guards its fields.
type directoryWatches struct {
	group  *directoryGroup
	held   map[int32]struct{}
	events []directoryEvent
	// lost reports that events may be missing from the queue.
	lost bool
}

// Lock order: platform journal, then sharedDirectories, then the group.
var sharedDirectories struct {
	mu    sync.Mutex
	group *directoryGroup
}

var errDirectoryGroupRetired = errors.New("the directory watches were closed")

func newDirectoryWatches() *directoryWatches {
	sharedDirectories.mu.Lock()
	defer sharedDirectories.mu.Unlock()
	group := sharedDirectories.group
	if group == nil {
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			return nil
		}
		// #nosec G115 -- A successfully created Linux file descriptor is nonnegative.
		file := os.NewFile(uintptr(fd), "inotify")
		raw, err := file.SyscallConn()
		if err != nil {
			_ = file.Close() //nolint:errcheck // An instance without watches has nothing to flush.
			return nil
		}
		reading, stop := context.WithCancel(context.Background())
		group = &directoryGroup{fd: fd, file: file, stop: stop, done: make(chan struct{}),
			watching: make(map[int32]map[*directoryWatches]struct{}), members: make(map[*directoryWatches]struct{})}
		sharedDirectories.group = group
		go group.read(reading, raw)
	}
	watches := &directoryWatches{group: group, held: make(map[int32]struct{})}
	group.mu.Lock()
	group.members[watches] = struct{}{}
	group.mu.Unlock()
	return watches
}

// add watches a directory for this journal. The kernel returns the same watch
// for a directory that another journal already tracks.
//
// Events queued before the call must not reach this journal, which reads the
// directory only afterwards. Events queued after the watch exists must reach
// it, or a directory that is replaced at once would leave the journal with a
// watch on the old one. So the queue is emptied before the kernel is asked,
// and nothing is read between its answer and the registration.
func (w *directoryWatches) add(install func(int, string, uint32) (int, error), path string, mask uint32) (int, error) {
	group := w.group
	group.mu.Lock()
	defer group.mu.Unlock()
	if group.retired {
		return 0, errDirectoryGroupRetired
	}
	if len(group.members) > 1 {
		if err := group.pump(context.Background()); err != nil {
			return 0, err
		}
	}
	watch, err := install(group.fd, path, mask)
	if err != nil {
		return 0, err
	}
	// #nosec G115 -- Linux inotify watch descriptors are signed 32-bit kernel values returned through an int API.
	descriptor := int32(watch)
	trackers := group.watching[descriptor]
	if trackers == nil {
		trackers = make(map[*directoryWatches]struct{})
		group.watching[descriptor] = trackers
	}
	trackers[w] = struct{}{}
	w.held[descriptor] = struct{}{}
	return watch, nil
}

// take returns the events since the last call and whether any may be missing.
func (w *directoryWatches) take(ctx context.Context) ([]directoryEvent, bool, error) {
	group := w.group
	group.mu.Lock()
	defer group.mu.Unlock()
	if group.retired {
		return nil, true, nil
	}
	if err := group.pump(ctx); err != nil {
		if !errors.Is(err, errDirectoryQueueBusy) {
			return nil, true, err
		}
		w.lost = true
	}
	events, lost := w.events, w.lost
	w.events, w.lost = nil, false
	return events, lost, nil
}

// read empties the queue each time it becomes readable until the group
// closes. It takes the group mutex for each buffer, so neither a check nor a
// close waits behind a queue that keeps filling. A failed read has marked
// every journal and stops the reader. The checks still read the queue for
// themselves.
func (g *directoryGroup) read(ctx context.Context, raw syscall.RawConn) {
	defer close(g.done)
	//nolint:errcheck // Closing the group ends the wait with an error, and every other ending is covered above.
	_ = raw.Read(func(uintptr) bool {
		for ctx.Err() == nil {
			g.mu.Lock()
			if g.retired {
				g.mu.Unlock()
				return true
			}
			empty, err := g.readBuffer()
			g.mu.Unlock()
			if err != nil {
				return true
			}
			if empty {
				return false
			}
		}
		return true
	})
}

// directoryPumpBuffers bounds one synchronous pump, like fanotifyPumpBuffers.
const directoryPumpBuffers = 256

var errDirectoryQueueBusy = errors.New("the inotify queue kept filling")

// pump reads and delivers every queued event, up to directoryPumpBuffers
// buffers. The caller holds the group mutex.
func (g *directoryGroup) pump(ctx context.Context) error {
	for range directoryPumpBuffers {
		if err := ctx.Err(); err != nil {
			return err
		}
		empty, err := g.readBuffer()
		if err != nil || empty {
			return err
		}
	}
	return errDirectoryQueueBusy
}

// readBuffer reads and delivers one buffer of queued events and reports
// whether the queue was empty. The caller holds the group mutex.
func (g *directoryGroup) readBuffer() (bool, error) {
	count, err := unix.Read(g.fd, g.buffer[:])
	switch {
	case count > 0:
		return false, g.deliver(g.buffer[:count])
	case errors.Is(err, unix.EINTR):
		return false, nil
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EWOULDBLOCK):
		return true, nil
	case err == nil:
		err = errors.New("empty inotify read")
	}
	g.everyone()
	return false, err
}

// deliver hands each event to the journals that track its directory. The
// caller holds the group mutex.
func (g *directoryGroup) deliver(data []byte) error {
	for offset := 0; offset < len(data); {
		if len(data)-offset < unix.SizeofInotifyEvent {
			g.everyone()
			return errors.New("short inotify event")
		}
		// #nosec G115 -- Preserve the kernel's signed 32-bit inotify descriptor bit pattern.
		watch := int32(binary.NativeEndian.Uint32(data[offset : offset+4]))
		mask := binary.NativeEndian.Uint32(data[offset+4 : offset+8])
		length := int(binary.NativeEndian.Uint32(data[offset+12 : offset+16]))
		offset += unix.SizeofInotifyEvent
		if length > len(data)-offset {
			g.everyone()
			return errors.New("truncated inotify event name")
		}
		name := strings.TrimRight(string(data[offset:offset+length]), "\x00")
		offset += length
		if mask&unix.IN_Q_OVERFLOW != 0 {
			g.everyone()
			continue
		}
		trackers := g.watching[watch]
		for member := range trackers {
			member.queue(directoryEvent{watch: watch, mask: mask, name: name})
		}
		if mask&unix.IN_IGNORED != 0 {
			// The kernel has dropped the watch and never reuses its number
			// while the instance lives.
			for member := range trackers {
				delete(member.held, watch)
			}
			delete(g.watching, watch)
		}
	}
	return nil
}

func (w *directoryWatches) queue(event directoryEvent) {
	if w.lost || len(w.events) != 0 && w.events[len(w.events)-1] == event {
		return
	}
	if len(w.events) == directoryEventLimit {
		w.events, w.lost = nil, true
		return
	}
	w.events = append(w.events, event)
}

// everyone reports a possible gap to all journals.
func (g *directoryGroup) everyone() {
	for member := range g.members {
		member.events, member.lost = nil, true
	}
}

// directoryReleaseBatch bounds the removals between two reads of the queue.
// Every removed watch queues one event, and the default queue holds 16384.
const directoryReleaseBatch = 1024

// close releases the directories that no other journal tracks. The last
// journal closes the instance, which drops all of them at once.
func (w *directoryWatches) close() error {
	if w == nil || w.group == nil {
		return nil
	}
	// Serialize the replacement of the group with the release. The reader
	// only takes group.mu, which is released before waiting for it.
	sharedDirectories.mu.Lock()
	defer sharedDirectories.mu.Unlock()
	group := w.group
	group.mu.Lock()
	if group.retired {
		group.mu.Unlock()
		return nil
	}
	if _, joined := group.members[w]; !joined {
		group.mu.Unlock()
		return nil
	}
	delete(group.members, w)
	if len(group.members) != 0 {
		group.release(w)
		group.mu.Unlock()
		return nil
	}
	group.retired = true
	group.watching = nil
	if sharedDirectories.group == group {
		sharedDirectories.group = nil
	}
	group.mu.Unlock()
	group.stop()
	err := group.file.Close()
	<-group.done
	return err
}

// release drops one journal from its directories. The caller holds the group
// mutex.
func (g *directoryGroup) release(w *directoryWatches) {
	removed := 0
	for watch := range w.held {
		trackers := g.watching[watch]
		delete(trackers, w)
		if len(trackers) != 0 {
			continue
		}
		delete(g.watching, watch)
		// #nosec G115 -- The kernel returned this nonnegative descriptor.
		_, _ = unix.InotifyRmWatch(g.fd, uint32(watch)) //nolint:errcheck // A watch the kernel already dropped is reported as missing.
		if removed++; removed%directoryReleaseBatch == 0 {
			// A failed read has told every remaining journal.
			_ = g.pump(context.Background()) //nolint:errcheck // See above.
		}
	}
	w.held = nil
}
