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
	"syscall"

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
	// journal. The group mutex guards them and revalidating.
	opens   map[fanotifyFileKey]int
	changed bool
	// revalidating protects this journal's own verification opens, which
	// it must count, from being settled by another journal.
	revalidating bool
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
type fanotifyGroup struct {
	mu       sync.Mutex
	fd       int
	tracking map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}
	members  map[*fanotifyFileJournal]struct{}
	buffer   [64 << 10]byte
}

// Lock order: platform journal, then sharedFanotify, then the group.
var sharedFanotify struct {
	mu    sync.Mutex
	group *fanotifyGroup
}

func newFanotifyFileJournal(maximum int) *fanotifyFileJournal {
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
		group = &fanotifyGroup{fd: fd, tracking: make(map[fanotifyFileKey]map[*fanotifyFileJournal]struct{}),
			members: make(map[*fanotifyFileJournal]struct{})}
		sharedFanotify.group = group
	}
	journal := &fanotifyFileJournal{
		group:        group,
		maximum:      maximum,
		proofs:       make(map[fanotifyFileKey]snapshotFileProof),
		fsidByDevice: make(map[uint64][2]int32),
		opens:        make(map[fanotifyFileKey]int),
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
	if _, exists := j.proofs[key]; exists {
		return true
	}
	if len(j.proofs) >= j.maximum {
		return false
	}
	proof := snapshotFileProof{path: path, info: info, fingerprint: fingerprint}
	trackers := group.tracking[key]
	if len(trackers) == 0 {
		if err := unix.FanotifyMark(group.fd, unix.FAN_MARK_ADD, snapshotFanotifyMask, int(file.Fd()), ""); err != nil {
			return false
		}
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
// lease, or would have closed it and emitted a change event of its own.
// Without this, overlapping journals would revalidate each other's
// verification opens forever. The caller holds the group mutex.
func (g *fanotifyGroup) settle(verifier *fanotifyFileJournal, key fanotifyFileKey, proof snapshotFileProof) {
	for member := range g.tracking[key] {
		if member == verifier || member.revalidating {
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

func (j *fanotifyFileJournal) setRevalidating(revalidating bool) {
	j.group.mu.Lock()
	j.revalidating = revalidating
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

// drain returns the opens of tracked files and whether any other event, an
// overflow or an unreadable event reached this journal since the last drain.
// The opens of the leased files are settled for the other journals.
func (j *fanotifyFileJournal) drain(ctx context.Context, leased []leasedSnapshotFile) (map[fanotifyFileKey]int, bool, error) {
	group := j.group
	group.mu.Lock()
	defer group.mu.Unlock()
	if err := group.pump(ctx); err != nil {
		return nil, false, err
	}
	for _, verified := range leased {
		key, ok := j.fileKey(verified.file, verified.proof.info)
		if ok && snapshotReadLeaseCurrent(verified.file) {
			group.settle(j, key, verified.proof)
		}
	}
	opens, changed := j.opens, j.changed
	j.opens, j.changed = make(map[fanotifyFileKey]int), false
	return opens, changed, nil
}

// pump reads every queued event and delivers it to the journals that track
// its file. The caller holds the group mutex.
func (g *fanotifyGroup) pump(ctx context.Context) error {
	everyone := func() {
		for member := range g.members {
			member.changed = true
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, err := unix.Read(g.fd, g.buffer[:])
		switch {
		case count > 0:
			for offset := 0; offset < count; {
				if count-offset < unix.FAN_EVENT_METADATA_LEN {
					everyone()
					return fmt.Errorf("short fanotify metadata: %d bytes", count-offset)
				}
				event := g.buffer[offset:count]
				eventLength := int(binary.NativeEndian.Uint32(event[0:4]))
				metadataLength := int(binary.NativeEndian.Uint16(event[6:8]))
				if event[4] != unix.FANOTIFY_METADATA_VERSION || eventLength < metadataLength ||
					metadataLength < unix.FAN_EVENT_METADATA_LEN || eventLength > len(event) {
					everyone()
					return errors.New("invalid fanotify metadata")
				}
				mask := binary.NativeEndian.Uint64(event[8:16])
				reportedFD := fanotifyInt32(event[16:20])
				if reportedFD >= 0 {
					if closeErr := unix.Close(int(reportedFD)); closeErr != nil {
						everyone()
						return closeErr
					}
				}
				offset += eventLength
				if mask&unix.FAN_Q_OVERFLOW != 0 {
					everyone()
					continue
				}
				key, ok := fanotifyEventKey(event[:eventLength], metadataLength)
				if !ok {
					everyone()
					continue
				}
				for member := range g.tracking[key] {
					if mask&^uint64(unix.FAN_OPEN) != 0 {
						member.changed = true
					} else {
						member.opens[key]++
					}
				}
			}
		case err == nil:
			continue
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EWOULDBLOCK):
			return nil
		default:
			everyone()
			return err
		}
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
	sharedFanotify.mu.Lock()
	defer sharedFanotify.mu.Unlock()
	group.mu.Lock()
	defer group.mu.Unlock()
	delete(group.members, j)
	if len(group.members) == 0 {
		// Closing the group removes every mark at once.
		if sharedFanotify.group == group {
			sharedFanotify.group = nil
		}
		return unix.Close(group.fd)
	}
	for key, proof := range j.proofs {
		trackers := group.tracking[key]
		delete(trackers, j)
		if len(trackers) == 0 {
			delete(group.tracking, key)
			group.unmark(key, proof.path)
		}
	}
	return nil
}

// unmark removes the mark of a file no journal tracks any more. The path must
// still name the marked file; otherwise the mark stays until the group closes,
// because removing it could drop another file's mark. An O_PATH descriptor
// emits no open event for the journals that remain, and the mark is removed
// through its magic link, which names exactly the checked file.
func (g *fanotifyGroup) unmark(key fanotifyFileKey, path string) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(fd) //nolint:errcheck // A read-only descriptor opened only to name the mark has nothing to flush.
	var statfs unix.Statfs_t
	handle, _, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH)
	if err != nil || unix.Fstatfs(fd, &statfs) != nil || statfs.Fsid.Val != key.fsid ||
		handle.Type() != key.handleType || string(handle.Bytes()) != key.handle {
		return
	}
	// #nosec G115 -- A successfully opened Linux file descriptor is nonnegative.
	target := "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10)
	_ = unix.FanotifyMark(g.fd, unix.FAN_MARK_REMOVE, snapshotFanotifyMask, unix.AT_FDCWD, target) //nolint:errcheck // A mark the kernel already dropped needs no removal.
}
