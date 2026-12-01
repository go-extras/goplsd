package watch

import (
	"context"
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A flat, qualified leaf can use its name stream for both pathname-relative
// attribute observations. When the directory has no generation it still
// receives an independent second membership listing.
func (c *reuseParentCache) validateSparseScalarLeaf(ctx context.Context, parent *os.Root, name string, before fs.FileInfo,
	entries map[string]Fingerprint, index int,
) (bool, bool) {
	node := c.manifest.nodes[index]
	for child := node.firstChild; child >= 0; child = c.manifest.nodes[child].nextSibling {
		entry := entries[c.manifest.nodes[child].path]
		if !entry.Mode.IsRegular() || entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
			return false, false
		}
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 {
		return false, false
	}
	stream, err := parent.OpenFile(name, unix.O_DIRECTORY, 0)
	if err != nil {
		return false, false
	}
	// #nosec G115 -- negative Darwin device IDs were rejected above.
	valid := c.validateSparseStream(ctx, stream, before, uint32(stat.Dev), entries, index)
	if stream.Close() != nil || !valid {
		return false, false
	}
	entry := entries[node.path]
	after, err := parent.Lstat(name)
	if err != nil || !os.SameFile(before, after) || !c.directDirectoryIdentity(ctx, after, entry, index) {
		return true, false
	}
	if entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		_, valid = c.validateDirectDirectoryNames(ctx, parent, name, after, entry, index)
		return true, valid
	}
	return true, true
}

func (c *reuseParentCache) validateSparseStream(ctx context.Context, stream *os.File, before fs.FileInfo, device uint32,
	entries map[string]Fingerprint, index int,
) bool {
	node := c.manifest.nodes[index]
	info, err := stream.Stat()
	if err != nil || !os.SameFile(before, info) || !c.directDirectoryIdentity(ctx, info, entries[node.path], index) {
		return false
	}
	var filesystem unix.Statfs_t
	if unix.Fstatfs(int(stream.Fd()), &filesystem) != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		return false
	}
	if !matchDirectoryNames(c.manifest, index, func(visit func(string) error) error {
		return readDirectoryStream(stream, visit)
	}) {
		return false
	}
	for child := node.firstChild; child >= 0; child = c.manifest.nodes[child].nextSibling {
		path := c.manifest.nodes[child].path
		name := filepath.Base(path)
		entry := entries[path]
		if ctx.Err() != nil || !sparseFileAttributesMatch(stream, name, device, entry) ||
			!sparseFileAttributesMatch(stream, name, device, entry) {
			return false
		}
	}
	return true
}

func sparseFileAttributesMatch(directory *os.File, name string, device uint32, entry Fingerprint) bool {
	if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
		return false
	}
	part, err := unix.BytePtrFromString(name)
	if err != nil {
		return false
	}
	const common = bulkFileAttributes &^ unix.ATTR_CMN_NAME
	const fileBytes = 68
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: common, Fileattr: unix.ATTR_FILE_DATALENGTH}
	var record [bulkHeaderBytes + fileBytes + 4]byte
	//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
	// #nosec G103 -- The synchronous call does not retain the buffers.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTAT, directory.Fd(), uintptr(unsafe.Pointer(part)),
		uintptr(unsafe.Pointer(&attributes)), uintptr(unsafe.Pointer(&record[0])), uintptr(len(record)),
		unix.FSOPT_ATTR_CMN_EXTENDED|unix.FSOPT_NOFOLLOW)
	runtime.KeepAlive(directory)
	length := binary.NativeEndian.Uint32(record[:4])
	return errno == 0 && length >= bulkHeaderBytes+fileBytes && uint64(length) <= uint64(len(record)) &&
		binary.NativeEndian.Uint32(record[4:8]) == common && binary.NativeEndian.Uint32(record[16:20]) == unix.ATTR_FILE_DATALENGTH &&
		bulkFileMatches(record[bulkHeaderBytes:bulkHeaderBytes+fileBytes], device, entry)
}
