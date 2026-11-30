//go:build linux

package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
	fd           int
	maximum      int
	proofs       map[fanotifyFileKey]snapshotFileProof
	fsidByDevice map[uint64][2]int32
}

func newFanotifyFileJournal(maximum int) *fanotifyFileJournal {
	fd, err := unix.FanotifyInit(
		unix.FAN_CLASS_NOTIF|unix.FAN_REPORT_FID|unix.FAN_CLOEXEC|unix.FAN_NONBLOCK,
		unix.O_RDONLY|unix.O_LARGEFILE|unix.O_CLOEXEC,
	)
	if err != nil {
		return nil
	}
	return &fanotifyFileJournal{
		fd:           fd,
		maximum:      maximum,
		proofs:       make(map[fanotifyFileKey]snapshotFileProof),
		fsidByDevice: make(map[uint64][2]int32),
	}
}

func (j *fanotifyFileJournal) supports(path string) bool {
	_, _, err := unix.NameToHandleAt(unix.AT_FDCWD, path, 0)
	return err == nil
}

func (j *fanotifyFileJournal) add(file *os.File, path string, info fs.FileInfo, fingerprint Fingerprint) bool {
	key, ok := j.fileKey(file, info)
	if !ok {
		return false
	}
	if _, exists := j.proofs[key]; exists {
		return true
	}
	if len(j.proofs) >= j.maximum {
		return false
	}
	if err := unix.FanotifyMark(j.fd, unix.FAN_MARK_ADD, snapshotFanotifyMask, int(file.Fd()), ""); err != nil {
		return false
	}
	j.proofs[key] = snapshotFileProof{path: path, info: info, fingerprint: fingerprint}
	return true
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

func (j *fanotifyFileJournal) drain(ctx context.Context, buffer []byte) (map[fanotifyFileKey]int, bool, error) {
	opens := make(map[fanotifyFileKey]int)
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		count, err := unix.Read(j.fd, buffer)
		switch {
		case count > 0:
			for offset := 0; offset < count; {
				if count-offset < unix.FAN_EVENT_METADATA_LEN {
					return nil, false, fmt.Errorf("short fanotify metadata: %d bytes", count-offset)
				}
				event := buffer[offset:count]
				eventLength := int(binary.NativeEndian.Uint32(event[0:4]))
				metadataLength := int(binary.NativeEndian.Uint16(event[6:8]))
				if event[4] != unix.FANOTIFY_METADATA_VERSION || eventLength < metadataLength ||
					metadataLength < unix.FAN_EVENT_METADATA_LEN || eventLength > len(event) {
					return nil, false, errors.New("invalid fanotify metadata")
				}
				mask := binary.NativeEndian.Uint64(event[8:16])
				reportedFD := fanotifyInt32(event[16:20])
				if reportedFD >= 0 {
					if closeErr := unix.Close(int(reportedFD)); closeErr != nil {
						return nil, false, closeErr
					}
				}
				if mask&unix.FAN_Q_OVERFLOW != 0 {
					return opens, true, nil
				}
				key, ok := fanotifyEventKey(event[:eventLength], metadataLength)
				if !ok {
					return opens, true, nil
				}
				if mask&^uint64(unix.FAN_OPEN) != 0 {
					return opens, true, nil
				}
				opens[key]++
				offset += eventLength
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
	if j == nil || j.fd < 0 {
		return nil
	}
	err := unix.Close(j.fd)
	j.fd = -1
	return err
}
