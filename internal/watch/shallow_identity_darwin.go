package watch

import (
	"bytes"
	"encoding/binary"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const shallowAttributes = unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE |
	unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_CHGTIME | unix.ATTR_CMN_FLAGS |
	unix.ATTR_CMN_GEN_COUNT | unix.ATTR_CMN_USERACCESS | unix.ATTR_CMN_FILEID

// Keep the full fixed-width observation so a root, access, or generation
// change falls back to directory enumeration. No evidence is persisted.
type shallowDirectoryState [100]byte

func observeShallowDirectory(binding rootBinding) (shallowDirectoryState, bool) {
	var state shallowDirectoryState
	pinned, ok := binding.info.Sys().(*syscall.Stat_t)
	if !ok || pinned.Dev < 0 {
		return state, false
	}
	if !shallowDirectoryAttributes(binding.physical, shallowAttributes, state[:]) || !shallowStateMatches(state, pinned) {
		return shallowDirectoryState{}, false
	}
	return state, true
}

func shallowDirectoryAttributes(path string, commonAttrs uint32, state []byte) bool {
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return false
	}
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: commonAttrs}
	const noFollowAny = 0x800 // FSOPT_NOFOLLOW_ANY from Darwin sys/attr.h.
	//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
	// #nosec G103 -- The synchronous call does not retain the input or output storage.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&attributes)),
		uintptr(unsafe.Pointer(&state[0])), uintptr(len(state)), unix.FSOPT_ATTR_CMN_EXTENDED|noFollowAny, 0)
	return errno == 0
}

// Compare a previously authorized directory's structural attributes. The
// retained scanner still checks list and search access by opening each pinned
// root after both membership passes and all selected-file checks.
func sameShallowDirectoryGeneration(binding rootBinding, previous shallowDirectoryState) bool {
	if previous == (shallowDirectoryState{}) {
		return false
	}
	const identityAttributes = shallowAttributes &^ unix.ATTR_CMN_USERACCESS
	var state [96]byte
	if !shallowDirectoryAttributes(binding.physical, identityAttributes, state[:]) {
		return false
	}
	read := binary.NativeEndian
	return read.Uint32(state[:4]) == uint32(len(state)) && read.Uint32(state[4:8]) == identityAttributes &&
		bytes.Equal(state[24:88], previous[24:88]) && bytes.Equal(state[88:96], previous[92:100])
}

func shallowStateMatches(state shallowDirectoryState, pinned *syscall.Stat_t) bool {
	const directory = 2 // Darwin VDIR.
	const listAndSearch = unix.R_OK | unix.X_OK
	read := binary.NativeEndian
	// #nosec G115 -- Device numbers below zero are rejected before this call.
	device := uint32(pinned.Dev)
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	birthSeconds, birthNanos := uint64(pinned.Birthtimespec.Sec), uint64(pinned.Birthtimespec.Nsec)
	return read.Uint32(state[:4]) == uint32(len(state)) && read.Uint32(state[4:8]) == shallowAttributes &&
		read.Uint32(state[24:28]) == device && read.Uint32(state[28:32]) == directory &&
		read.Uint64(state[32:40]) == birthSeconds && read.Uint64(state[40:48]) == birthNanos &&
		read.Uint32(state[80:84])&unix.SF_FIRMLINK == 0 && read.Uint32(state[84:88]) != 0 &&
		read.Uint32(state[88:92])&listAndSearch == listAndSearch && read.Uint64(state[92:100]) == pinned.Ino
}

func shallowDirectoryFilesystem(root *os.Root) bool {
	stream, err := root.Open(".")
	if err != nil {
		return false
	}
	var filesystem unix.Statfs_t
	statErr := unix.Fstatfs(int(stream.Fd()), &filesystem)
	return stream.Close() == nil && statErr == nil && unix.ByteSliceToString(filesystem.Fstypename[:]) == "apfs"
}
