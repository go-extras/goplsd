package watch

import (
	"bytes"
	"context"
	"encoding/binary"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A source list includes files outside any existing checkout manifest. Ask
// for identity, ownership, permissions and both clocks on every file.
const sourceAttrs = bulkNameAttributes | unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE |
	unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_CHGTIME | unix.ATTR_CMN_OWNERID |
	unix.ATTR_CMN_GRPID | unix.ATTR_CMN_ACCESSMASK | unix.ATTR_CMN_FLAGS | unix.ATTR_CMN_FILEID

// VisitSourceDirectory enumerates an open APFS directory for a source list.
// The caller owns the directory fence and must bind each child directory
// before descent. Names refer to page and are valid only during visit.
// Only Dev, Ino, Mode, Uid, Gid, Size, Mtim and Ctim are supplied.
func VisitSourceDirectory(ctx context.Context, fd int, page []byte, visit func([]byte, unix.Stat_t) bool) bool {
	if len(page) == 0 {
		return false
	}
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  sourceAttrs | unix.ATTR_CMN_ERROR,
		Fileattr:    unix.ATTR_FILE_DATALENGTH,
	}
	for ctx.Err() == nil {
		//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
		// #nosec G103 G115 -- The descriptor is open for this synchronous call, which retains no pointers.
		count, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTBULK, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
			uintptr(unsafe.Pointer(&page[0])), uintptr(len(page)), unix.FSOPT_ATTR_CMN_EXTENDED, 0)
		if errno != 0 || count > uintptr(len(page)/bulkHeaderBytes) {
			return false
		}
		if count == 0 {
			return true
		}
		tail := page
		for range count {
			if len(tail) < bulkHeaderBytes {
				return false
			}
			size := binary.NativeEndian.Uint32(tail)
			if size < bulkHeaderBytes || size%8 != 0 || uint64(size) > uint64(len(tail)) {
				return false
			}
			name, st, ok := sourceRecord(fd, tail[:size])
			if !ok || !visit(name, st) {
				return false
			}
			tail = tail[size:]
		}
	}
	return false
}

func sourceRecord(fd int, record []byte) ([]byte, unix.Stat_t, bool) {
	var st unix.Stat_t
	if len(record) < bulkHeaderBytes {
		return nil, st, false
	}
	name, start, attrs, ok := deepRecordName(record)
	if !ok || attrs&^unix.ATTR_CMN_ERROR != sourceAttrs || len(record) < start+64 ||
		bytes.Equal(name, []byte(".")) || bytes.Equal(name, []byte("..")) {
		return nil, st, false
	}
	fields := record[start:]
	read := binary.NativeEndian
	mode := read.Uint32(fields[48:])
	if mode > 0xffff || read.Uint32(fields[52:])&unix.SF_FIRMLINK != 0 {
		return nil, st, false
	}
	// #nosec G115 -- A Darwin dev_t uses the low 32 bits. Mode fits uint16.
	st.Dev, st.Mode = int32(read.Uint32(fields)), uint16(mode)
	st.Mtim, st.Ctim = leafTime(fields[8:]), leafTime(fields[24:])
	st.Uid, st.Gid = read.Uint32(fields[40:]), read.Uint32(fields[44:])
	st.Ino = read.Uint64(fields[56:])
	kind := read.Uint32(fields[4:])
	switch {
	case kind == bulkRegularFile && mode&unix.S_IFMT == unix.S_IFREG:
		if len(fields) < 72 || read.Uint32(record[16:]) != unix.ATTR_FILE_DATALENGTH ||
			read.Uint32(record[start-8:]) < 8+72 {
			return nil, st, false
		}
		// #nosec G115 -- Preserve the signed size from the kernel.
		st.Size = int64(read.Uint64(fields[64:]))
		return name, st, st.Size >= 0
	case kind == 2 && mode&unix.S_IFMT == unix.S_IFDIR: // Darwin VDIR.
		// A covered directory's bulk record can name the vnode under
		// a mount. Recheck the live name and obtain the directory size.
		var live unix.Stat_t
		if read.Uint32(record[start-8:]) < 8+64 || unix.Fstatat(fd, string(name), &live, unix.AT_SYMLINK_NOFOLLOW) != nil ||
			st.Dev != live.Dev || st.Ino != live.Ino || st.Mode != live.Mode || st.Mtim != live.Mtim || st.Ctim != live.Ctim ||
			st.Uid != live.Uid || st.Gid != live.Gid {
			return nil, st, false
		}
		return name, live, true
	}
	return nil, st, false
}
