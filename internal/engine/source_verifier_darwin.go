package engine

import "golang.org/x/sys/unix"

func sourceFilesystem(fd int) bool {
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && unix.ByteSliceToString(st.Fstypename[:]) == "apfs"
}
