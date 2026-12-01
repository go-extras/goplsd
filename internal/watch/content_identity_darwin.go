package watch

import (
	"crypto/sha256"
	"encoding/binary"
	"io/fs"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func contentReuseFilesystem(string) bool {
	return true
}

type contentReuseDomains struct{}

func newContentReuseDomains() contentReuseDomains {
	return contentReuseDomains{}
}

func (contentReuseDomains) lookup(string) (uint64, bool) {
	// Generation counts are independently validated per file, so a single
	// scanner-local cache domain is sufficient for the cheap capability gate.
	return 0, true
}

func contentReuseIdentity(path string, info fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 {
		return [reuseIdentitySize]byte{}, false
	}
	generation, ok := fileGeneration(path)
	if !ok {
		return [reuseIdentitySize]byte{}, false
	}
	// #nosec G115 -- the negative dev_t values were rejected above.
	return darwinReuseKey(uint32(stat.Dev), stat.Ino, stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec, generation), true
}

func darwinReuseKey(device uint32, inode uint64, bornSeconds, bornNanos int64, generation uint32) [reuseIdentitySize]byte {
	var data [5 * 8]byte
	binary.LittleEndian.PutUint64(data[0:8], uint64(device))
	binary.LittleEndian.PutUint64(data[8:16], inode)
	// #nosec G115 -- two's-complement bit encoding intentionally preserves pre-epoch birth times.
	binary.LittleEndian.PutUint64(data[16:24], uint64(bornSeconds))
	// #nosec G115 -- the signed ABI field retains its bit pattern.
	binary.LittleEndian.PutUint64(data[24:32], uint64(bornNanos))
	binary.LittleEndian.PutUint64(data[32:40], uint64(generation))
	digest := sha256.Sum256(data[:])
	return [reuseIdentitySize]byte(digest[:reuseIdentitySize])
}

func fileGeneration(path string) (uint32, bool) {
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return 0, false
	}
	attributes := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_GEN_COUNT,
	}
	result := struct {
		Length     uint32
		Returned   attributeSet
		Generation uint32
	}{}
	//nolint:staticcheck // A libSystem wrapper would require cgo; the pure-Go release uses this stable Darwin ABI and fails closed on errno.
	// #nosec G103 -- the synchronous documented syscall receives exact live request/result buffers and retains neither pointer.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(&result)), unsafe.Sizeof(result), unix.FSOPT_ATTR_CMN_EXTENDED|unix.FSOPT_NOFOLLOW, 0)
	if errno != 0 || result.Returned.Commonattr&unix.ATTR_CMN_GEN_COUNT == 0 || result.Generation == 0 {
		return 0, false
	}
	return result.Generation, true
}

// ATTR_CMN_RETURNED_ATTRS yields attribute_set_t, not the request-side
// attrlist. The former has five uint32 bitmaps and no leading bitmap count.
type attributeSet struct {
	Commonattr uint32
	Volattr    uint32
	Dirattr    uint32
	Fileattr   uint32
	Forkattr   uint32
}
