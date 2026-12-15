package watch

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// RestartShallowScope identifies the local APFS mounts of the pinned shallow
// roots for this boot. Unsupported or aliased roots cannot reuse digests.
func (o Options) RestartShallowScope() [sha256.Size]byte {
	if len(o.ShallowRoots) == 0 || len(o.bindings) == 0 || os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return [sha256.Size]byte{}
	}
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || len(boot) != 36 {
		return [sha256.Size]byte{}
	}

	hash := sha256.New()
	_, _ = hash.Write([]byte(boot))
	mounts := make(map[int32][sha256.Size]byte)
	for _, path := range o.ShallowRoots {
		binding, ok := o.bindings[path]
		if !ok || binding.incarnation == "" || binding.physical != path {
			continue
		}
		info, ok := binding.info.Sys().(*syscall.Stat_t)
		if !ok || info.Dev < 0 {
			return [sha256.Size]byte{}
		}
		mount, found := mounts[info.Dev]
		if !found {
			mount, ok = restartShallowMount(path, binding)
			if !ok {
				return [sha256.Size]byte{}
			}
			mounts[info.Dev] = mount
		}
		// #nosec G115 -- A successfully pinned Darwin path fits in PATH_MAX.
		_, _ = hash.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(path))))
		_, _ = hash.Write([]byte(path))
		_, _ = hash.Write(mount[:])
	}
	if len(mounts) == 0 {
		return [sha256.Size]byte{}
	}
	return [sha256.Size]byte(hash.Sum(nil))
}

func restartShallowMount(path string, binding rootBinding) (_ [sha256.Size]byte, trusted bool) {
	base, err := openScanRoot(path, binding)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	defer func() { trusted = base.root.Close() == nil && trusted }()
	stream, err := base.root.Open(".")
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	defer func() { trusted = stream.Close() == nil && trusted }()

	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(stream.Fd()), &fs); err != nil ||
		fs.Flags&unix.MNT_LOCAL == 0 || unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" {
		return [sha256.Size]byte{}, false
	}
	volume, ok := restartVolumeUUID(stream)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	hash := sha256.New()
	var zero [1]byte
	for _, name := range []string{unix.ByteSliceToString(fs.Mntfromname[:]), unix.ByteSliceToString(fs.Mntonname[:])} {
		if name == "" {
			return [sha256.Size]byte{}, false
		}
		_, _ = hash.Write([]byte(name))
		_, _ = hash.Write(zero[:])
	}
	_, _ = hash.Write(volume[:])
	// #nosec G115 -- The boot-local fsid's signed fields retain their bit patterns.
	_, _ = hash.Write(binary.LittleEndian.AppendUint32(nil, uint32(fs.Fsid.Val[0])))
	// #nosec G115 -- The boot-local fsid's signed fields retain their bit patterns.
	_, _ = hash.Write(binary.LittleEndian.AppendUint32(nil, uint32(fs.Fsid.Val[1])))
	_, _ = hash.Write(binary.LittleEndian.AppendUint32(nil, fs.Flags))
	return [sha256.Size]byte(hash.Sum(nil)), true
}

func restartVolumeUUID(stream *os.File) ([16]byte, bool) {
	var result struct {
		length   uint32
		returned attributeSet
		uuid     [16]byte
	}
	attributes := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_RETURNED_ATTRS,
		Volattr:     unix.ATTR_VOL_INFO | unix.ATTR_VOL_UUID,
	}
	//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
	// #nosec G103 -- The syscall does not retain either live buffer pointer.
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, stream.Fd(), uintptr(unsafe.Pointer(&attributes)),
		uintptr(unsafe.Pointer(&result)), unsafe.Sizeof(result), 0, 0)
	runtime.KeepAlive(stream)
	return result.uuid, errno == 0 && result.length == uint32(unsafe.Sizeof(result)) &&
		result.returned.Volattr&unix.ATTR_VOL_UUID != 0 && result.uuid != ([16]byte{})
}

func restartShallowReadAccess(path string) bool { return unix.Access(path, unix.R_OK) == nil }
