package workspace

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func platformGitAnchor(path string) (gitAnchorObservation, bool) {
	return platformGitObservation(path, syscall.S_IFDIR)
}

func platformGitMarker(path string) (gitAnchorObservation, bool) {
	return platformGitObservation(path, syscall.S_IFREG)
}

func platformGitObservation(path string, fileType uint16) (gitAnchorObservation, bool) {
	var stat syscall.Stat_t
	if err := syscall.Lstat(path, &stat); err != nil || stat.Mode&syscall.S_IFMT != fileType ||
		stat.Ino == 0 || stat.Birthtimespec == (syscall.Timespec{}) {
		return gitAnchorObservation{}, false
	}
	return gitAnchorObservation{
		identity: gitAnchorIdentity{device: stat.Dev, inode: stat.Ino,
			birthSeconds: stat.Birthtimespec.Sec, birthNanos: stat.Birthtimespec.Nsec},
		modified: [2]int64{stat.Mtimespec.Sec, stat.Mtimespec.Nsec},
		changed:  [2]int64{stat.Ctimespec.Sec, stat.Ctimespec.Nsec},
	}, true
}

// APFS provides the timestamp precision and incarnation data used by the
// before-and-after fences. Other volumes use ordinary Git discovery.
func supportsGitAnchor(path string) bool {
	var filesystem unix.Statfs_t
	return unix.Statfs(path, &filesystem) == nil && unix.ByteSliceToString(filesystem.Fstypename[:]) == "apfs"
}
