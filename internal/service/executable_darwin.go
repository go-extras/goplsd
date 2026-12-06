package service

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"syscall"
	"unsafe"
)

// The proc_info call and the layout of struct proc_regionwithpathinfo from
// <sys/proc_info.h>, which are the same on arm64 and amd64.
const (
	procInfoCallPIDInfo   = 2
	procPIDRegionPathInfo = 8
	regionWithPathSize    = 1272
	regionAddressOffset   = 80
	regionSizeOffset      = 88
	regionDeviceOffset    = 96
	regionInodeOffset     = 104
)

// openRunningExecutable opens the file at the executable's path only if it is
// the image this process runs: the file that maps the program text has the
// same device and inode. After an upgrade replaced the path, the file there
// belongs to another build, and the service refuses rather than digest it.
func openRunningExecutable() (_ *os.File, err error) {
	var region [regionWithPathSize]byte
	anchor := reflect.ValueOf(openRunningExecutable).Pointer()
	// #nosec G103 -- the kernel fills region, which outlives the call.
	count, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(os.Getpid()),
		procPIDRegionPathInfo, anchor, uintptr(unsafe.Pointer(&region[0])), uintptr(len(region)))
	if errno != 0 {
		return nil, fmt.Errorf("%w: proc_info: %w", errUnidentifiedExecutable, errno)
	}
	start := binary.NativeEndian.Uint64(region[regionAddressOffset:])
	size := binary.NativeEndian.Uint64(region[regionSizeOffset:])
	device := binary.NativeEndian.Uint32(region[regionDeviceOffset:])
	inode := binary.NativeEndian.Uint64(region[regionInodeOffset:])
	// The call reports the first region at or above the address, so check
	// that it contains the program text.
	if count != uintptr(len(region)) || uint64(anchor) < start || uint64(anchor)-start >= size || inode == 0 {
		return nil, fmt.Errorf("%w: no file maps the program text", errUnidentifiedExecutable)
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path) // #nosec G304 -- the running executable, not caller input.
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, file.Close())
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	// #nosec G115 -- dev_t and vst_dev are the same 32 bits with different signedness.
	if !ok || uint32(stat.Dev) != device || stat.Ino != inode {
		return nil, fmt.Errorf("%w: %s is no longer the running program, as after an upgrade", errUnidentifiedExecutable, path)
	}
	return file, nil
}
