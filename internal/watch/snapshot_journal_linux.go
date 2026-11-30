//go:build linux

package watch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

const snapshotDirectoryMask = unix.IN_ATTRIB | unix.IN_CLOSE_WRITE | unix.IN_CREATE |
	unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MODIFY | unix.IN_MOVE_SELF |
	unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_UNMOUNT | unix.IN_DONT_FOLLOW |
	unix.IN_EXCL_UNLINK | unix.IN_ONLYDIR

const snapshotFileMask = unix.IN_ATTRIB | unix.IN_CLOSE_WRITE | unix.IN_DELETE_SELF |
	unix.IN_MODIFY | unix.IN_MOVE_SELF | unix.IN_OPEN | unix.IN_UNMOUNT |
	unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

type platformSnapshotJournal struct {
	mu      sync.Mutex
	fd      int
	maximum int
	watched map[string]int32
	proofs  map[int32]snapshotFileProof
	dirty   bool
	closed  bool
	buffer  [64 << 10]byte
}

type snapshotFileProof struct {
	path        string
	info        fs.FileInfo
	fingerprint Fingerprint
}

func newPlatformSnapshotJournal(options Options) *platformSnapshotJournal {
	for path, binding := range options.bindings {
		if filepath.Clean(path) != filepath.Clean(binding.physical) || !snapshotJournalFilesystem(binding.physical) {
			return nil
		}
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	maximum := options.MaxFiles
	if len(options.bindings) <= int(^uint(0)>>1)-maximum {
		maximum += len(options.bindings)
	}
	journal := &platformSnapshotJournal{fd: fd, maximum: maximum, watched: make(map[string]int32), proofs: make(map[int32]snapshotFileProof)}
	for _, binding := range options.bindings {
		journal.watchDirectory(binding.physical)
	}
	if journal.dirty {
		_ = journal.close() //nolint:errcheck // Setup has already failed closed and this constructor cannot return a cleanup error.
		return nil
	}
	return journal
}

func snapshotJournalFilesystem(path string) bool {
	var info unix.Statfs_t
	if err := unix.Statfs(path, &info); err != nil {
		return false
	}
	switch int64(info.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	default:
		return false
	}
}

func (j *platformSnapshotJournal) watchDirectory(path string) {
	_, _ = j.addWatch(path, snapshotDirectoryMask)
}

// A temporary read lease proves that no writable descriptor or shared
// writable mapping predates the file watch. The watch then observes every
// later open, including one through an outside hard link, before it can create
// a writable mapping. SIGWINCH is harmless if a conflicting open races the
// short lease window; the default SIGIO action could terminate the daemon.
func (j *platformSnapshotJournal) watchFile(parent *os.Root, name, path string, expected fs.FileInfo, fingerprint Fingerprint) {
	file, err := parent.Open(name)
	if err != nil {
		j.invalidate()
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			j.invalidate()
		}
	}()
	leased, err := file.Stat()
	if err != nil || !sameSnapshotFile(expected, leased) {
		j.invalidate()
		return
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETOWN, os.Getpid()); err != nil {
		j.invalidate()
		return
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETSIG, int(unix.SIGWINCH)); err != nil {
		j.invalidate()
		return
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		j.invalidate()
		return
	}
	watch, watched := j.addWatch(path, snapshotFileMask)
	if watched {
		j.mu.Lock()
		if !j.dirty && !j.closed {
			j.proofs[watch] = snapshotFileProof{path: path, info: leased, fingerprint: fingerprint}
		}
		j.mu.Unlock()
	}
	after, afterErr := parent.Lstat(name)
	if afterErr != nil || !sameSnapshotFile(leased, after) {
		j.invalidate()
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_UNLCK); err != nil {
		j.invalidate()
	}
}

func sameSnapshotFile(left, right fs.FileInfo) bool {
	return os.SameFile(left, right) && left.Mode() == right.Mode() && left.Size() == right.Size() && left.ModTime().Equal(right.ModTime())
}

func (j *platformSnapshotJournal) addWatch(path string, mask uint32) (int32, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dirty || j.closed {
		return 0, false
	}
	path = filepath.Clean(path)
	if watch, exists := j.watched[path]; exists {
		return watch, true
	}
	if len(j.watched) >= j.maximum {
		j.dirty = true
		return 0, false
	}
	watch, err := unix.InotifyAddWatch(j.fd, path, mask)
	if err != nil {
		j.dirty = true
		return 0, false
	}
	// #nosec G115 -- Linux inotify watch descriptors are signed 32-bit kernel values returned through an int API.
	descriptor := int32(watch)
	j.watched[path] = descriptor
	return descriptor, true
}

func (j *platformSnapshotJournal) invalidate() {
	j.mu.Lock()
	j.dirty = true
	j.mu.Unlock()
}

func (j *platformSnapshotJournal) current(ctx context.Context) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dirty || j.closed {
		return false, nil
	}
	opens, changed, err := j.drain(ctx)
	if err != nil {
		j.dirty = true
		return false, err
	}
	if changed {
		j.dirty = true
		return false, nil
	}
	if len(opens) == 0 {
		return true, nil
	}
	verified := make(map[int32]struct{}, len(opens))
	for watch := range opens {
		proof, ok := j.proofs[watch]
		if !ok {
			j.dirty = true
			return false, nil
		}
		current, err := j.verifyOpenedFile(ctx, proof)
		if err != nil {
			return false, err
		}
		if !current {
			j.dirty = true
			return false, nil
		}
		verified[watch] = struct{}{}
	}
	// Each verification above opens its watched file once. Drain those known
	// self-events. Any other event or a second open may represent a concurrent
	// writer, so fail closed and rebuild the complete snapshot.
	selfOpens, changed, err := j.drain(ctx)
	if err != nil {
		j.dirty = true
		return false, err
	}
	if changed || len(selfOpens) != len(verified) {
		j.dirty = true
		return false, nil
	}
	for watch := range verified {
		if selfOpens[watch] != 1 {
			j.dirty = true
			return false, nil
		}
	}
	return true, nil
}

// drain distinguishes definite content/topology events from IN_OPEN. Inotify
// does not expose an open's access mode, so an open without a write event is
// revalidated below rather than invalidating the entire snapshot. A writer
// either conflicts with the short read lease, emits a definite event, or
// changes the exact content proof.
func (j *platformSnapshotJournal) drain(ctx context.Context) (map[int32]int, bool, error) {
	opens := make(map[int32]int)
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		count, err := unix.Read(j.fd, j.buffer[:])
		switch {
		case count > 0:
			for offset := 0; offset+unix.SizeofInotifyEvent <= count; {
				// #nosec G115 -- Preserve the kernel's signed 32-bit inotify descriptor bit pattern.
				watch := int32(binary.NativeEndian.Uint32(j.buffer[offset : offset+4]))
				mask := binary.NativeEndian.Uint32(j.buffer[offset+4 : offset+8])
				length := int(binary.NativeEndian.Uint32(j.buffer[offset+12 : offset+16]))
				if mask&^uint32(unix.IN_OPEN) != 0 {
					return opens, true, nil
				}
				opens[watch]++
				offset += unix.SizeofInotifyEvent + length
			}
		case err == nil:
			continue
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EWOULDBLOCK):
			return opens, false, nil
		default:
			return nil, false, err
		}
	}
}

func (j *platformSnapshotJournal) verifyOpenedFile(ctx context.Context, proof snapshotFileProof) (current bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	file, err := os.Open(proof.path)
	if err != nil {
		return false, nil
	}
	defer func() {
		if err := file.Close(); err != nil {
			current = false
		}
	}()
	before, err := file.Stat()
	if err != nil || !sameSnapshotFile(proof.info, before) {
		return false, nil
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETOWN, os.Getpid()); err != nil {
		return false, nil
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETSIG, int(unix.SIGWINCH)); err != nil {
		return false, nil
	}
	if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		return false, nil
	}
	defer func() {
		if _, err := unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_UNLCK); err != nil {
			current = false
		}
	}()
	fingerprint := proof.fingerprint
	identity, supported := contentReuseIdentity(proof.path, before)
	supported = supported && contentReuseFilesystem(proof.path)
	if !supported || fingerprint.ReuseIdentity == ([reuseIdentitySize]byte{}) || identity != fingerprint.ReuseIdentity {
		length := fingerprint.Size
		if fingerprint.HeaderBytes > 0 {
			length = int64(fingerprint.HeaderBytes)
		}
		digest := sha256.New()
		remaining := length
		for remaining > 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			chunk := min(int64(len(j.buffer)), remaining)
			read, readErr := file.Read(j.buffer[:chunk])
			if read > 0 {
				_, _ = digest.Write(j.buffer[:read])
				remaining -= int64(read)
			}
			if readErr != nil || read == 0 {
				return false, nil
			}
		}
		if [sha256.Size]byte(digest.Sum(nil)) != fingerprint.Digest {
			return false, nil
		}
	}
	after, err := file.Stat()
	pathInfo, pathErr := os.Lstat(proof.path)
	return err == nil && pathErr == nil && sameSnapshotFile(proof.info, after) && sameSnapshotFile(after, pathInfo), nil
}

func (j *platformSnapshotJournal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	return unix.Close(j.fd)
}
