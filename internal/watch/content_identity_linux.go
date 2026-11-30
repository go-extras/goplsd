package watch

import (
	"crypto/sha256"
	"encoding/binary"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

var linuxContentReuseSupported = sync.OnceValue(func() bool {
	var name unix.Utsname
	if err := unix.Uname(&name); err != nil {
		return false
	}
	release := make([]byte, 0, len(name.Release))
	for _, value := range name.Release {
		if value == 0 {
			break
		}
		release = append(release, byte(value))
	}
	return linuxKernelAtLeast613(string(release))
})

func linuxKernelAtLeast613(release string) bool {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	return majorErr == nil && minorErr == nil && (major > 6 || major == 6 && minor >= 13)
}

func contentReuseFilesystem(path string) bool {
	if !linuxContentReuseSupported() {
		return false
	}
	var info unix.Statfs_t
	if err := unix.Statfs(path, &info); err != nil {
		return false
	}
	// Linux 6.13 enabled multigrain ctime for these local filesystems. Once
	// ctime has been observed, their next data change is guaranteed to expose a
	// distinct value. Keep unknown, network, and layered filesystems on the
	// complete-hash path because statfs does not prove the backing inode type.
	switch int64(info.Type) {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	default:
		return false
	}
}

func contentReuseDomain(path string) (uint64, bool) {
	if !linuxContentReuseSupported() {
		return 0, false
	}
	var info unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT,
		unix.STATX_MNT_ID_UNIQUE, &info); err != nil || info.Mask&unix.STATX_MNT_ID_UNIQUE == 0 {
		return 0, false
	}
	return info.Mnt_id, true
}

func contentReuseIdentity(_ string, info fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return [reuseIdentitySize]byte{}, false
	}
	var data [4 * 8]byte
	binary.LittleEndian.PutUint64(data[0:8], uint64(stat.Dev))
	binary.LittleEndian.PutUint64(data[8:16], stat.Ino)
	binary.LittleEndian.PutUint64(data[16:24], uint64(stat.Ctim.Sec))
	binary.LittleEndian.PutUint64(data[24:32], uint64(stat.Ctim.Nsec))
	digest := sha256.Sum256(data[:])
	return [reuseIdentitySize]byte(digest[:reuseIdentitySize]), true
}
