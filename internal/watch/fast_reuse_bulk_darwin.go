package watch

import (
	"context"
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

const bulkReuseCommon = unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_NAME | unix.ATTR_CMN_DEVID |
	unix.ATTR_CMN_OBJTYPE | unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_GEN_COUNT |
	unix.ATTR_CMN_ACCESSMASK | unix.ATTR_CMN_FLAGS | unix.ATTR_CMN_FILEID

func bulkLeafNode(node reuseManifestNode) bool {
	return node.childCount >= 8 && node.childCount <= 512 && node.subtreeSize == node.childCount+1
}

type bulkReuseFile struct {
	path string
	seen bool
}

// validateBulkLeaf replaces individual observations only when every file in an
// APFS leaf directory supplies the same qualified identity as its saved proof.
// Unknown filesystem records return false to the ordinary validation path.
func (c *reuseParentCache) validateBulkLeaf(ctx context.Context, directory *os.Root, info fs.FileInfo,
	entries map[string]Fingerprint, index int,
) (valid bool) {
	node := c.manifest.nodes[index]
	if !bulkLeafNode(node) || ctx.Err() != nil {
		return false
	}
	entry := entries[node.path]
	identity, err := directoryIdentity(directory, info)
	if err != nil || identity != entry.DirectoryIdentity || info.Mode() != entry.Mode {
		return false
	}
	if entry.ReuseIdentity != ([reuseIdentitySize]byte{}) {
		current, ok := c.contentReuseIdentity(node.path, info)
		if !ok || current != entry.ReuseIdentity {
			return false
		}
	}
	files := make(map[string]bulkReuseFile, node.childCount)
	for child := node.firstChild; child >= 0; child = c.manifest.nodes[child].nextSibling {
		path := c.manifest.nodes[child].path
		fingerprint := entries[path]
		if !fingerprint.Mode.IsRegular() || fingerprint.ReuseIdentity == ([reuseIdentitySize]byte{}) {
			return false
		}
		files[filepath.Base(path)] = bulkReuseFile{path: path}
	}
	listing, err := directory.Open(".")
	if err != nil {
		return false
	}
	defer func() {
		if err := listing.Close(); err != nil {
			valid = false
		}
	}()
	// Reading directory records alone does not grant lookup rights on its children.
	if err := unix.Faccessat(int(listing.Fd()), ".", unix.X_OK, unix.AT_EACCESS); err != nil {
		return false
	}
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(listing.Fd()), &filesystem); err != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		return false
	}
	var seen int
	for ctx.Err() == nil {
		records, ok := bulkReuseRead(listing, c.buffer[:])
		if !ok {
			return false
		}
		if records == 0 {
			return seen == len(files)
		}
		remaining := c.buffer[:]
		for range records {
			if len(remaining) < 4 {
				return false
			}
			length := int(binary.NativeEndian.Uint32(remaining[:4]))
			if length < 32 || length > len(remaining) || length%8 != 0 {
				return false
			}
			record := remaining[:length]
			remaining = remaining[length:]
			name, ok := bulkReuseName(record)
			if !ok {
				return false
			}
			if name == ".git" {
				continue
			}
			file, ok := files[name]
			if !ok || file.seen || !bulkReuseRecordMatches(record, entries[file.path]) {
				return false
			}
			file.seen = true
			files[name] = file
			seen++
		}
	}
	return false
}

func bulkReuseRead(directory *os.File, buffer []byte) (int, bool) {
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: bulkReuseCommon, Fileattr: unix.ATTR_FILE_DATALENGTH}
	//nolint:staticcheck // The pure-Go build uses the same Darwin syscall ABI as getattrlist.
	// #nosec G103 -- The synchronous call receives exact request and result buffers and retains neither pointer.
	count, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTBULK, directory.Fd(), uintptr(unsafe.Pointer(&attributes)),
		uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), unix.FSOPT_ATTR_CMN_EXTENDED, 0)
	if errno != 0 || count > uintptr(len(buffer)/32) {
		return 0, false
	}
	return int(count), true
}

func bulkReuseName(record []byte) (string, bool) {
	if binary.NativeEndian.Uint32(record[4:8])&unix.ATTR_CMN_NAME == 0 {
		return "", false
	}
	// Attribute references count from the reference field at byte 24. A high
	// offset, including a negative signed offset, cannot point into this record.
	start := 24 + int(binary.NativeEndian.Uint32(record[24:28]))
	length := int(binary.NativeEndian.Uint32(record[28:32]))
	if start < 32 || start >= len(record) || length <= 1 || length > len(record)-start || record[start+length-1] != 0 {
		return "", false
	}
	return string(record[start : start+length-1]), true
}

func bulkReuseRecordMatches(record []byte, expected Fingerprint) bool {
	const regularFile = 1 // Darwin VREG.
	if len(record) < 100 || binary.NativeEndian.Uint32(record[4:8]) != bulkReuseCommon ||
		binary.NativeEndian.Uint32(record[16:20]) != unix.ATTR_FILE_DATALENGTH ||
		binary.NativeEndian.Uint32(record[36:40]) != regularFile ||
		binary.NativeEndian.Uint32(record[76:80])&unix.SF_FIRMLINK != 0 {
		return false
	}
	mode := binary.NativeEndian.Uint32(record[72:76])
	size := binary.NativeEndian.Uint64(record[92:100])
	// #nosec G115 -- Darwin timespec fields are signed and retain their bit pattern.
	modifiedSeconds := int64(binary.NativeEndian.Uint64(record[56:64]))
	modifiedNanos := binary.NativeEndian.Uint64(record[64:72])
	generation := binary.NativeEndian.Uint32(record[80:84])
	// #nosec G115 -- Time.Nanosecond always returns a value in [0, 999999999].
	expectedNanos := uint64(expected.Modified.Nanosecond())
	if generation == 0 || expected.Size < 0 || size != uint64(expected.Size) ||
		modifiedSeconds != expected.Modified.Unix() || modifiedNanos != expectedNanos ||
		mode&0o7777 != bulkReuseMode(expected.Mode) {
		return false
	}
	device := binary.NativeEndian.Uint32(record[32:36])
	inode := binary.NativeEndian.Uint64(record[84:92])
	// #nosec G115 -- Darwin timespec fields are signed and retain their bit pattern.
	bornSeconds := int64(binary.NativeEndian.Uint64(record[40:48]))
	// #nosec G115 -- Darwin timespec fields are signed and retain their bit pattern.
	bornNanos := int64(binary.NativeEndian.Uint64(record[48:56]))
	return darwinReuseKey(device, inode, bornSeconds, bornNanos, generation) == expected.ReuseIdentity
}

func bulkReuseMode(mode fs.FileMode) uint32 {
	permissions := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		permissions |= unix.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		permissions |= unix.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		permissions |= unix.S_ISVTX
	}
	return permissions
}
