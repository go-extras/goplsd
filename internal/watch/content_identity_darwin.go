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
	attrs, ok := fileChangeAttributes(path)
	if !ok || !attrs.matchesFile(stat) {
		return [reuseIdentitySize]byte{}, false
	}
	// #nosec G115 -- negative device identifiers were rejected above.
	return darwinReuseKey(uint32(stat.Dev), stat.Ino, stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec, attrs.Generation), true
}

func darwinReuseKey(device uint32, inode uint64, bornSeconds, bornNanos int64, generation uint32) [reuseIdentitySize]byte {
	var data [5 * 8]byte
	binary.LittleEndian.PutUint64(data[0:8], uint64(device))
	binary.LittleEndian.PutUint64(data[8:16], inode)
	// #nosec G115 -- two's-complement bit encoding intentionally preserves pre-epoch birth times.
	binary.LittleEndian.PutUint64(data[16:24], uint64(bornSeconds))
	// #nosec G115 -- two's-complement bit encoding intentionally preserves the signed ABI field.
	binary.LittleEndian.PutUint64(data[24:32], uint64(bornNanos))
	binary.LittleEndian.PutUint64(data[32:40], uint64(generation))
	digest := sha256.Sum256(data[:])
	return [reuseIdentitySize]byte(digest[:reuseIdentitySize])
}

// Darwin packs getattrlist fields on four-byte boundaries, including 64-bit
// values. Keep their ABI order and decode those values without Go padding.
type darwinFileChange struct {
	Length       uint32
	Returned     attributeSet
	Device       int32
	BirthSeconds [8]byte
	BirthNanos   [8]byte
	Generation   uint32
	FileID       [8]byte
}

func (a darwinFileChange) matchesFile(stat *syscall.Stat_t) bool {
	// #nosec G115 -- compare the signed ABI timestamp by its two's-complement bits.
	return a.Device == stat.Dev && binary.NativeEndian.Uint64(a.FileID[:]) == stat.Ino &&
		binary.NativeEndian.Uint64(a.BirthSeconds[:]) == uint64(stat.Birthtimespec.Sec) &&
		binary.NativeEndian.Uint64(a.BirthNanos[:]) == uint64(stat.Birthtimespec.Nsec)
}

func fileChangeAttributes(path string) (darwinFileChange, bool) {
	var result darwinFileChange
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return darwinFileChange{}, false
	}
	const required = unix.ATTR_CMN_DEVID | unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_GEN_COUNT | unix.ATTR_CMN_FILEID
	attributes := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_RETURNED_ATTRS | required,
	}
	//nolint:staticcheck // A libSystem wrapper would require cgo; the pure-Go release uses this stable Darwin ABI and fails closed on errno.
	// #nosec G103 -- the synchronous documented syscall receives exact live request/result buffers and retains neither pointer.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(&result)), unsafe.Sizeof(result), unix.FSOPT_ATTR_CMN_EXTENDED|unix.FSOPT_NOFOLLOW, 0)
	if errno != 0 || result.Length != uint32(unsafe.Sizeof(result)) || result.Returned.Commonattr&required != required || result.Generation == 0 {
		return darwinFileChange{}, false
	}
	return result, true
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
