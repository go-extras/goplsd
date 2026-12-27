//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const snapshotFanotifyMask = unix.FAN_OPEN | unix.FAN_MODIFY | unix.FAN_CLOSE_WRITE |
	unix.FAN_ATTRIB | unix.FAN_DELETE_SELF | unix.FAN_MOVE_SELF

type fanotifyFileKey struct {
	fsid       [2]int32
	handleType int32
	handle     string
}

type fanotifyFileJournal struct {
	group        *fanotifyGroup
	maximum      int
	proofs       map[fanotifyFileKey]snapshotFileProof
	fsidByDevice map[uint64][2]int32
	// opens and changed collect the events the group delivered to this
	// journal. The opens are those of other processes. The group mutex guards
	// them and revalidating.
	opens   map[fanotifyFileKey]int
	changed bool
	// A nonzero written key identifies the only changed inode, and only
	// if all its events were ordinary writes. Loss of coverage clears it.
	written       fanotifyFileKey
	multiplePaths bool
	// revalidating lets checks that share a tracked file wait, so that the
	// first one settles the opens for all of them. Closing the channel wakes
	// the waiting checks.
	revalidating chan struct{}
	// idle verifies this journal's queued opens when no request is
	// checking it. The group calls it without holding its mutex.
	idle func()
	// mark asks the kernel for a new mark. refused is its error.
	mark    func(int, uint, uint64, int, string) error
	refused error
}

// leasedSnapshotFile is a file whose recorded content was verified while its
// read lease excluded writers.
type leasedSnapshotFile struct {
	file  *os.File
	proof snapshotFileProof
}

// fanotifyGroup is the process's one notification group for snapshot file
// proofs. The kernel limits inode marks per user, and the journals of sibling
// build profiles track largely the same module cache and SDK files, so a file
// costs one mark however many journals track it. Every event reaches each
// journal that tracks its file; an overflow reaches all of them.
//
// The kernel also limits the queue of an unprivileged group, by default to
// 16384 events, and replaces what does not fit with one overflow event. One
// package load opens thousands of the files that every journal tracks, so the
// group reads its queue whenever it becomes readable instead of only when a
// journal drains. Every read happens under the group mutex, so a drain, which
// reads the rest of the queue first, never misses an event already read. The
// reader holds the mutex for one buffer at a time, so neither a drain nor the
// last close waits behind a queue that keeps filling.
type fanotifyGroup struct {
	mu sync.Mutex
	fd int
	// file owns fd and lets the reader wait in the runtime poller. Closing
	// the group cancels the reader's pump with stop and then closes file,
	// which ends its wait; done closes when the reader has returned.
	file *os.File
	stop context.CancelFunc
	done chan struct{}
	// source reads queued events; it reads fd unless a test replaces it.
	source func([]byte) (int, error)
	// self is the ID of this process. Its opens of the tracked files only
	// read, so they prove nothing about the content. The kernel reports the
	// ID of the listening process also to an unprivileged group.
	self     int32
	tracking map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}
	members  map[*fanotifyFileJournal]struct{}
	// unmarked holds the files whose marks were removed since the queue was
	// last found empty. Events of the removed marks may still be queued, so
	// a journal that marks such a file again first reads the queue, which
	// delivers those events to no one.
	unmarked map[fanotifyFileKey]struct{}
	// retired invalidates every surviving journal before closing the fd.
	// The journal can outlive the group, but must never use its fd again.
	retired bool
	// stranded holds the files whose marks could not be removed because
	// their path no longer names the marked file. Such a mark keeps queueing
	// events for no journal, so a journal that tracks the file again reads
	// the queue first.
	stranded map[fanotifyFileKey]struct{}
	// idleTimer runs settleIdle once the queue has stayed empty for
	// fanotifyIdleDelay.
	idleTimer *time.Timer
	buffer    [64 << 10]byte
}

// fanotifyIdleDelay is how long, in nanoseconds, the queue must stay empty
// before the group asks idle journals to verify their queued opens. A
// package load by another process opens thousands of the files that every
// journal tracks. Without this, the next request on a journal that nobody
// checked since then verifies all of those opens first: about 0.8 s for the
// 22,700 module cache files of the Tailscale corpus. Zero turns it off.
var fanotifyIdleDelay = func() *atomic.Int64 {
	delay := new(atomic.Int64)
	delay.Store(int64(500 * time.Millisecond))
	return delay
}()

// At fanotifyStrandedLimit the group drops all marks, even when another
// journal still uses it. Otherwise a single long-lived journal per retired
// group could keep consuming the per-user mark quota indefinitely.
var fanotifyStrandedLimit = 4096

// Lock order: platform journal, then sharedFanotify, then the group.
var sharedFanotify struct {
	mu    sync.Mutex
	group *fanotifyGroup
}

func newFanotifyFileJournal(maximum int, idle func()) *fanotifyFileJournal {
	sharedFanotify.mu.Lock()
	defer sharedFanotify.mu.Unlock()
	group := sharedFanotify.group
	if group == nil {
		fd, err := unix.FanotifyInit(
			unix.FAN_CLASS_NOTIF|unix.FAN_REPORT_FID|unix.FAN_CLOEXEC|unix.FAN_NONBLOCK,
			unix.O_RDONLY|unix.O_LARGEFILE|unix.O_CLOEXEC,
		)
		if err != nil {
			return nil
		}
		// #nosec G115 -- A successfully created Linux file descriptor is nonnegative.
		file := os.NewFile(uintptr(fd), "fanotify")
		raw, err := file.SyscallConn()
		if err != nil {
			_ = file.Close() //nolint:errcheck // A group that has no marks has nothing to flush.
			return nil
		}
		reading, stop := context.WithCancel(context.Background())
		// #nosec G115 -- A Linux process ID is a positive signed 32-bit value.
		group = &fanotifyGroup{self: int32(os.Getpid()), fd: fd, file: file, stop: stop, done: make(chan struct{}),
			source:   func(buffer []byte) (int, error) { return unix.Read(fd, buffer) },
			tracking: make(map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}),
			members:  make(map[*fanotifyFileJournal]struct{}),
			unmarked: make(map[fanotifyFileKey]struct{}),
			stranded: make(map[fanotifyFileKey]struct{})}
		sharedFanotify.group = group
		go group.read(reading, raw)
	}
	journal := &fanotifyFileJournal{
		group:        group,
		maximum:      maximum,
		proofs:       make(map[fanotifyFileKey]snapshotFileProof),
		fsidByDevice: make(map[uint64][2]int32),
		opens:        make(map[fanotifyFileKey]int),
		idle:         idle,
		mark:         unix.FanotifyMark,
	}
	group.mu.Lock()
	group.members[journal] = struct{}{}
	group.mu.Unlock()
	return journal
}

func (j *fanotifyFileJournal) supports(path string) bool {
	_, _, err := unix.NameToHandleAt(unix.AT_FDCWD, path, 0)
	return err == nil
}

// add marks the leased file for this journal. A file another journal already
// tracks keeps its mark, and this journal receives its later events as well.
func (j *fanotifyFileJournal) add(ctx context.Context, file *os.File, path string, info fs.FileInfo, fingerprint Fingerprint) bool {
	key, ok := j.fileKey(file, info)
	if !ok {
		return false
	}
	group := j.group
	group.mu.Lock()
	defer group.mu.Unlock()
	if group.retired {
		return false
	}
	if previous, exists := j.proofs[key]; exists {
		if previous.path != path {
			j.multiplePaths = true
		}
		return true
	}
	if len(j.proofs) >= j.maximum {
		return false
	}
	proof := snapshotFileProof{path: path, info: info, fingerprint: fingerprint}
	trackers := group.tracking[key]
	if len(trackers) == 0 {
		_, unmarked := group.unmarked[key]
		_, stranded := group.stranded[key]
		if unmarked || stranded {
			// An event of the file's previous mark may still be queued; it
			// must not reach this journal, whose scan already saw the file.
			if err := group.pump(ctx); err != nil {
				return false
			}
		}
		if err := j.mark(group.fd, unix.FAN_MARK_ADD, snapshotFanotifyMask, int(file.Fd()), ""); err != nil {
			j.refused = err
			return false
		}
		delete(group.stranded, key)
		trackers = make(map[*fanotifyFileJournal]struct{})
		group.tracking[key] = trackers
	} else {
		// The scan opened the file before this journal tracked it, as it
		// would have before a mark of its own existed. Deliver that open
		// only to the journals already tracking the file, and settle it for
		// them while the lease still proves the content.
		if err := group.pump(ctx); err != nil {
			return false
		}
		if snapshotReadLeaseCurrent(file) {
			group.settle(j, key, proof)
		}
	}
	trackers[j] = struct{}{}
	j.proofs[key] = proof
	return true
}

// settle discards the opens of key queued for other journals whose proof
// records the content that verifier has just verified under a read lease that
// is still current. Every such open happened before the lease was checked: a
// writer among them would hold the file open and so prevent or break the
// lease, or would have closed it and emitted a change event of its own. So
// one check of a file is enough for all overlapping journals. The caller holds
// the group mutex.
func (g *fanotifyGroup) settle(verifier *fanotifyFileJournal, key fanotifyFileKey, proof snapshotFileProof) {
	for member := range g.tracking[key] {
		if member == verifier || member.revalidating != nil {
			continue
		}
		recorded, ok := member.proofs[key]
		if ok && sameSnapshotFile(recorded.info, proof.info) &&
			recorded.fingerprint.Digest == proof.fingerprint.Digest &&
			recorded.fingerprint.Size == proof.fingerprint.Size &&
			recorded.fingerprint.HeaderBytes == proof.fingerprint.HeaderBytes {
			delete(member.opens, key)
		}
	}
}

// Two verifiers of the same file would both read it. Wait for the first one,
// which settles the opens of both, before taking any leases and without
// holding the group lock. Check the entire proof set:
// later batches can pick up opens outside the initial set. Disjoint
// checks and journals with no opens never have to wait for each other.
func (j *fanotifyFileJournal) beginRevalidation(ctx context.Context) bool {
	for ctx.Err() == nil {
		wait, reserved := j.reserveRevalidation()
		if !reserved || wait == nil {
			return reserved
		}
		select {
		case <-ctx.Done():
			return false
		case <-wait:
		}
	}
	return false
}

// reserveRevalidation makes one attempt to reserve the journal for
// revalidation. It returns reserved false when the group has retired or the
// journal has changed, and a channel to wait on when an overlapping peer
// holds a reservation; only reserved true with no channel reserves it.
func (j *fanotifyFileJournal) reserveRevalidation() (<-chan struct{}, bool) {
	g := j.group
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || j.changed {
		return nil, false
	}
	if wait := j.overlappingRevalidation(); wait != nil {
		return wait, true
	}
	j.revalidating = make(chan struct{})
	return nil, true
}

// The group mutex protects the check and the reservation as one operation.
func (j *fanotifyFileJournal) overlappingRevalidation() <-chan struct{} {
	for peer := range j.group.members {
		if peer.revalidating == nil || peer == j {
			continue
		}
		small, large := j.proofs, peer.proofs
		if len(small) > len(large) {
			small, large = large, small
		}
		for key := range small {
			if _, ok := large[key]; ok {
				return peer.revalidating
			}
		}
	}
	return nil
}

func (j *fanotifyFileJournal) endRevalidation() {
	j.group.mu.Lock()
	close(j.revalidating)
	j.revalidating = nil
	j.group.mu.Unlock()
}

func (j *fanotifyFileJournal) fileKey(file *os.File, info fs.FileInfo) (fanotifyFileKey, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fanotifyFileKey{}, false
	}
	device := uint64(stat.Dev)
	fsid, exists := j.fsidByDevice[device]
	if !exists {
		var statfs unix.Statfs_t
		if err := unix.Fstatfs(int(file.Fd()), &statfs); err != nil {
			return fanotifyFileKey{}, false
		}
		fsid = statfs.Fsid.Val
		j.fsidByDevice[device] = fsid
	}
	handle, _, err := unix.NameToHandleAt(int(file.Fd()), "", unix.AT_EMPTY_PATH)
	if err != nil {
		return fanotifyFileKey{}, false
	}
	return fanotifyFileKey{fsid: fsid, handleType: handle.Type(), handle: string(handle.Bytes())}, true
}

// The caller holds the group mutex. A retired group has already dropped
// its descriptor, and a busy queue could still contain a change.
func (j *fanotifyFileJournal) pumpLocked(ctx context.Context) error {
	if j.group.retired {
		j.invalidateChanges()
		return nil
	}
	if err := j.group.pump(ctx); err != nil {
		if !errors.Is(err, errFanotifyQueueBusy) {
			return err
		}
		j.invalidateChanges()
	}
	return nil
}

// Keep opens available to settle while an overlapping verifier finishes.
// Only the journal that acquired the reservation takes its pending map.
func (j *fanotifyFileJournal) pending(ctx context.Context) (opens, changed bool, err error) {
	j.group.mu.Lock()
	defer j.group.mu.Unlock()
	err = j.pumpLocked(ctx)
	return len(j.opens) != 0, j.changed, err
}

// drain returns the opens of tracked files and whether any other event, an
// overflow or an unreadable event reached this journal since the last drain.
// The opens of the leased files are settled for the other journals.
func (j *fanotifyFileJournal) drain(ctx context.Context, leased []leasedSnapshotFile) (map[fanotifyFileKey]int, bool, error) {
	group := j.group
	group.mu.Lock()
	defer group.mu.Unlock()
	if err := j.pumpLocked(ctx); err != nil {
		return nil, false, err
	}
	for _, verified := range leased {
		key, ok := j.fileKey(verified.file, verified.proof.info)
		if ok && snapshotReadLeaseCurrent(verified.file) {
			group.settle(j, key, verified.proof)
		}
	}
	opens, changed := j.opens, j.changed
	j.opens, j.changed, j.written = make(map[fanotifyFileKey]int), false, fanotifyFileKey{}
	return opens, changed, nil
}

// read empties the queue each time it becomes readable until the group
// closes. It takes the group mutex for each buffer and reads on until the
// queue is empty, because the poller reports only that the queue became
// readable. A failed read has marked every journal changed and stops the
// reader. So does a descriptor that cannot wait in the poller; in both cases
// the drains still read the queue for themselves and see an overflow.
func (g *fanotifyGroup) read(ctx context.Context, raw syscall.RawConn) {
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
			if empty && err == nil {
				g.scheduleIdle()
			}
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

// scheduleIdle restarts the idle timer while a journal that can verify its
// own opens has some queued. The reader calls it each time it empties the
// queue, so the timer fires only after the opens stop arriving. The caller
// holds the group mutex.
func (g *fanotifyGroup) scheduleIdle() {
	delay := time.Duration(fanotifyIdleDelay.Load())
	if delay <= 0 || len(g.idleJournals()) == 0 {
		return
	}
	if g.idleTimer == nil {
		g.idleTimer = time.AfterFunc(delay, g.settleIdle)
		return
	}
	g.idleTimer.Reset(delay)
}

// idleJournals returns the verifiers of the journals that have queued opens
// and no queued change. A change already makes the next check fail, so
// verifying opens would not help it. The caller holds the group mutex.
func (g *fanotifyGroup) idleJournals() []func() {
	var idle []func()
	for member := range g.members {
		if member.idle != nil && len(member.opens) != 0 && !member.changed {
			idle = append(idle, member.idle)
		}
	}
	return idle
}

// settleIdle lets each journal with queued opens verify them before a
// request needs it. It holds no group lock while a journal verifies,
// because a journal takes its own lock before the group's.
func (g *fanotifyGroup) settleIdle() {
	g.mu.Lock()
	var idle []func()
	if !g.retired {
		idle = g.idleJournals()
	}
	g.mu.Unlock()
	for _, verify := range idle {
		verify()
	}
}

// fanotifyPumpBuffers bounds one synchronous pump. A full queue of the
// default 16384 events fits in about sixteen buffers, so a pump that reads
// this many has found a queue that keeps filling, and holding the group mutex
// longer would hold off the drains and closes of every other journal.
const fanotifyPumpBuffers = 256

// errFanotifyQueueBusy reports a pump that stopped at its bound before the
// queue was empty. The events still queued are delivered later, but the
// caller cannot tell whether one of them is a change.
var errFanotifyQueueBusy = errors.New("the fanotify queue kept filling")

// pump reads every queued event and delivers it to the journals that track
// its file, up to fanotifyPumpBuffers buffers. The caller holds the group
// mutex.
func (g *fanotifyGroup) pump(ctx context.Context) error {
	for range fanotifyPumpBuffers {
		if err := ctx.Err(); err != nil {
			return err
		}
		empty, err := g.readBuffer()
		if err != nil || empty {
			return err
		}
	}
	return errFanotifyQueueBusy
}

// readBuffer reads and delivers one buffer of queued events and reports
// whether the queue was empty. The caller holds the group mutex.
func (g *fanotifyGroup) readBuffer() (bool, error) {
	for {
		count, err := g.source(g.buffer[:])
		switch {
		case count > 0:
			return false, g.deliver(g.buffer[:count])
		case errors.Is(err, unix.EINTR):
			// Let the caller count the attempt, check its context and, in
			// the reader, release the mutex before trying again.
			return false, nil
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EWOULDBLOCK):
			// Every event of a removed mark has been delivered by now.
			clear(g.unmarked)
			return true, nil
		case err == nil:
			g.everyone()
			return false, errors.New("empty fanotify read")
		default:
			g.everyone()
			return false, err
		}
	}
}

// deliver hands each event in data to the journals that track its file. An
// overflow, which stands for events the kernel dropped, and an event without a
// file the group can identify reach every journal. Malformed metadata reaches
// every journal too and ends the read, because the events after it cannot be
// found. The caller holds the group mutex.
func (g *fanotifyGroup) deliver(data []byte) error {
	for offset := 0; offset < len(data); {
		if len(data)-offset < unix.FAN_EVENT_METADATA_LEN {
			g.everyone()
			return fmt.Errorf("short fanotify metadata: %d bytes", len(data)-offset)
		}
		event := data[offset:]
		eventLength := int(binary.NativeEndian.Uint32(event[0:4]))
		metadataLength := int(binary.NativeEndian.Uint16(event[6:8]))
		if event[4] != unix.FANOTIFY_METADATA_VERSION || eventLength < metadataLength ||
			metadataLength < unix.FAN_EVENT_METADATA_LEN || eventLength > len(event) {
			g.everyone()
			return errors.New("invalid fanotify metadata")
		}
		mask := binary.NativeEndian.Uint64(event[8:16])
		reportedFD := fanotifyInt32(event[16:20])
		process := fanotifyInt32(event[20:24])
		if reportedFD >= 0 {
			if closeErr := unix.Close(int(reportedFD)); closeErr != nil {
				g.everyone()
				return closeErr
			}
		}
		offset += eventLength
		if mask&unix.FAN_Q_OVERFLOW != 0 {
			g.everyone()
			continue
		}
		if mask == unix.FAN_OPEN && process == g.self && process != 0 {
			continue
		}
		key, ok := fanotifyEventKey(event[:eventLength], metadataLength)
		if !ok {
			g.everyone()
			continue
		}
		for member := range g.tracking[key] {
			switch {
			case mask == unix.FAN_OPEN:
				member.opens[key]++
			case mask&(unix.FAN_MODIFY|unix.FAN_CLOSE_WRITE) != 0 &&
				mask&^uint64(unix.FAN_OPEN|unix.FAN_MODIFY|unix.FAN_CLOSE_WRITE) == 0 &&
				(!member.changed || member.written == key):
				member.changed, member.written = true, key
			default:
				member.invalidateChanges()
			}
		}
	}
	return nil
}

func (j *fanotifyFileJournal) invalidateChanges() {
	j.changed, j.written = true, fanotifyFileKey{}
}

func (g *fanotifyGroup) everyone() {
	for member := range g.members {
		member.invalidateChanges()
	}
}

func fanotifyEventKey(event []byte, metadataLength int) (fanotifyFileKey, bool) {
	for offset := metadataLength; offset+4 <= len(event); {
		infoType := event[offset]
		length := int(binary.NativeEndian.Uint16(event[offset+2 : offset+4]))
		if length < 4 || offset+length > len(event) {
			return fanotifyFileKey{}, false
		}
		if infoType == unix.FAN_EVENT_INFO_TYPE_FID {
			const fixed = 20
			if length < fixed {
				return fanotifyFileKey{}, false
			}
			handleBytes := int(binary.NativeEndian.Uint32(event[offset+12 : offset+16]))
			if handleBytes < 0 || fixed+handleBytes > length {
				return fanotifyFileKey{}, false
			}
			return fanotifyFileKey{
				fsid: [2]int32{
					fanotifyInt32(event[offset+4 : offset+8]),
					fanotifyInt32(event[offset+8 : offset+12]),
				},
				handleType: fanotifyInt32(event[offset+16 : offset+20]),
				handle:     string(event[offset+20 : offset+20+handleBytes]),
			}, true
		}
		offset += length
	}
	return fanotifyFileKey{}, false
}

func fanotifyInt32(data []byte) int32 {
	// #nosec G115 -- Decode the signed 32-bit bit pattern from the kernel fanotify ABI.
	return int32(binary.NativeEndian.Uint32(data))
}

func (j *fanotifyFileJournal) close() error {
	if j == nil || j.group == nil {
		return nil
	}
	group := j.group
	j.group = nil
	// Serialize group replacement with mark release. The reader only takes
	// group.mu, which is released before waiting for it.
	sharedFanotify.mu.Lock()
	defer sharedFanotify.mu.Unlock()
	group.mu.Lock()
	if group.retired {
		group.mu.Unlock()
		return nil
	}
	delete(group.members, j)
	if len(group.members) != 0 && group.releaseMarks(j) {
		group.mu.Unlock()
		return nil
	}

	// Stop all uses of the descriptor before closing it. In particular a
	// drain following a concurrent verification must force a fresh scan.
	group.retired = true
	if group.idleTimer != nil {
		group.idleTimer.Stop()
	}
	group.everyone()
	group.tracking, group.members = nil, nil
	group.stranded, group.unmarked = nil, nil
	if sharedFanotify.group == group {
		sharedFanotify.group = nil
	}
	group.mu.Unlock()
	group.stop()
	err := group.file.Close()
	<-group.done
	return err
}

// releaseMarks removes a departing journal from the group. Stop at the
// limit even within one large close. Closing the group drops the rest.
// The caller holds group.mu.
func (g *fanotifyGroup) releaseMarks(j *fanotifyFileJournal) bool {
	for key, proof := range j.proofs {
		trackers := g.tracking[key]
		delete(trackers, j)
		if len(trackers) != 0 {
			continue
		}
		delete(g.tracking, key)
		if g.unmark(key, proof.path) {
			g.unmarked[key] = struct{}{}
			continue
		}
		g.stranded[key] = struct{}{}
		if len(g.stranded) >= fanotifyStrandedLimit {
			return false
		}
	}
	return true
}

// unmark removes the mark of a file no journal tracks any more and reports
// whether it could. The path must still name the marked file; otherwise the
// mark stays until the group closes, because removing it could drop another
// file's mark. An O_PATH descriptor emits no open event for the journals that
// remain, and the mark is removed through its magic link, which names exactly
// the checked file.
func (g *fanotifyGroup) unmark(key fanotifyFileKey, path string) bool {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd) //nolint:errcheck // A read-only descriptor opened only to name the mark has nothing to flush.
	var statfs unix.Statfs_t
	handle, _, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil || unix.Fstatfs(fd, &statfs) != nil || statfs.Fsid.Val != key.fsid ||
		handle.Type() != key.handleType || string(handle.Bytes()) != key.handle {
		return false
	}
	// #nosec G115 -- A successfully opened Linux file descriptor is nonnegative.
	target := "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10)
	err = unix.FanotifyMark(g.fd, unix.FAN_MARK_REMOVE, snapshotFanotifyMask, unix.AT_FDCWD, target)
	// The kernel reports a mark it already dropped as missing.
	return err == nil || errors.Is(err, unix.ENOENT)
}
