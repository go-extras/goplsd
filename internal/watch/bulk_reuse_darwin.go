package watch

import (
	"bytes"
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

const (
	bulkMinFiles        = 5
	bulkMinShallowFiles = 5
	supportsShallowBulk = true

	bulkMaxChildren    = 2048
	bulkNameAttributes = unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_NAME
	bulkFileAttributes = bulkNameAttributes | unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE |
		unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_ACCESSMASK |
		unix.ATTR_CMN_FLAGS | unix.ATTR_CMN_GEN_COUNT | unix.ATTR_CMN_FILEID
	bulkHeaderBytes = 24 // Record length and five returned attribute masks.
	bulkRegularFile = 1  // Darwin VREG.
	bulkDirectory   = 2  // Darwin VDIR.
)

// Keep profitable flat directories together when splitting the work frontier.
func bulkReuseLeaf(node reuseManifestNode) bool {
	return node.childCount >= bulkMinFiles && node.childCount <= bulkMaxChildren && node.subtreeSize == node.childCount+1
}

// One scanner worker owns this bounded scratch. Both passes release their
// directory stream and reset their lookup before recursing into child roots.
type bulkDirectoryProof struct {
	page      []byte
	remaining map[string]int
	unmatched int
}

func (proof *bulkDirectoryProof) matches(ctx context.Context, directory *os.Root, info fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int,
) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 || !bulkDirectoryQualified(ctx, manifest, entries, index) {
		return false
	}
	stream, err := directory.Open(".")
	if err != nil {
		return false
	}
	// #nosec G115 -- negative Darwin device IDs were rejected above.
	valid := proof.readDirectory(ctx, stream, uint32(stat.Dev), manifest, entries, index)
	return stream.Close() == nil && valid
}

func bulkDirectoryQualified(ctx context.Context, manifest *reuseManifest, entries map[string]Fingerprint, index int) bool {
	node := manifest.nodes[index]
	if node.childCount < bulkMinFiles || node.childCount > bulkMaxChildren || ctx.Err() != nil {
		return false
	}
	files := 0
	for child := node.firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
		entry := entries[manifest.nodes[child].path]
		if entry.Mode.IsDir() {
			continue
		}
		if !entry.Mode.IsRegular() || entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
			return false
		}
		files++
	}
	return files >= bulkMinFiles
}

func (proof *bulkDirectoryProof) readDirectory(ctx context.Context, stream *os.File, device uint32,
	manifest *reuseManifest, entries map[string]Fingerprint, index int,
) bool {
	if proof.page == nil {
		proof.page = make([]byte, 64<<10)
		proof.remaining = make(map[string]int)
	}
	for child := manifest.nodes[index].firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
		proof.remaining[filepath.Base(manifest.nodes[child].path)] = int(child)
	}
	valid := proof.read(ctx, stream, device, manifest, entries, false)
	clear(proof.remaining)
	return valid
}

// A flat leaf needs two independent streams and no recursive directory
// authority. Open each stream within the already anchored parent.
func (c *reuseParentCache) validateBulkLeaf(ctx context.Context, parent *os.Root, name string, before fs.FileInfo,
	entries map[string]Fingerprint, index int,
) (handled, valid bool) {
	node := c.manifest.nodes[index]
	if node.childCount > 0 && node.childCount < bulkMinFiles && node.subtreeSize == node.childCount+1 {
		if handled, valid := c.validateSparseScalarLeaf(ctx, parent, name, before, entries, index); handled {
			return true, valid
		}
	}
	if !bulkReuseLeaf(node) || !bulkDirectoryQualified(ctx, c.manifest, entries, index) {
		return false, false
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 {
		return false, false
	}
	// #nosec G115 -- negative Darwin device IDs were rejected above.
	device := uint32(stat.Dev)
	pass := func() bool {
		stream, err := parent.OpenFile(name, unix.O_DIRECTORY, 0)
		if err != nil {
			return false
		}
		opened, err := stream.Stat()
		valid := err == nil && opened.Mode() == before.Mode() && os.SameFile(before, opened) &&
			c.validateBulkDirectoryIdentity(ctx, nil, opened, entries, index) &&
			c.bulk.readDirectory(ctx, stream, device, c.manifest, entries, index)
		return stream.Close() == nil && valid
	}
	if !pass() {
		return false, false
	}
	after, err := parent.Lstat(name)
	if err != nil || after.Mode() != before.Mode() || !os.SameFile(before, after) || !pass() {
		return true, false
	}
	final, err := parent.Lstat(name)
	return true, err == nil && final.Mode() == before.Mode() && os.SameFile(before, final)
}

func bulkShallowFileCount(count int) bool {
	return count >= bulkMinShallowFiles && count <= bulkMaxChildren
}

// The shallow verifier separately proves directory membership. These passes
// prove the selected regular files and leave other entries to that verifier.
func (proof *bulkDirectoryProof) matchesShallow(ctx context.Context, directory *os.Root, manifest *reuseManifest,
	entries map[string]Fingerprint, files []int,
) bool {
	if ctx.Err() != nil || !bulkShallowFileCount(len(files)) {
		return false
	}
	info, err := directory.Stat(".")
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Dev < 0 {
		return false
	}
	if proof.page == nil {
		proof.page = make([]byte, 64<<10)
		proof.remaining = make(map[string]int)
	}
	for range 2 {
		stream, err := directory.Open(".")
		if err != nil {
			return false
		}
		for _, index := range files {
			proof.remaining[filepath.Base(manifest.nodes[index].path)] = index
		}
		// #nosec G115 -- negative Darwin device IDs were rejected above.
		valid := proof.read(ctx, stream, uint32(stat.Dev), manifest, entries, true)
		clear(proof.remaining)
		if stream.Close() != nil || !valid {
			return false
		}
	}
	return true
}

func (proof *bulkDirectoryProof) read(ctx context.Context, stream *os.File, device uint32,
	manifest *reuseManifest, entries map[string]Fingerprint, selectedOnly bool,
) bool {
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(stream.Fd()), &filesystem); err != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		return false
	}
	attributes := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  bulkFileAttributes | unix.ATTR_CMN_ERROR,
		Fileattr:    unix.ATTR_FILE_DATALENGTH,
	}
	proof.unmatched = len(proof.remaining)
	remainingRecords := proof.unmatched + 1 // Include the optional .git entry.
	if selectedOnly {
		remainingRecords = bulkMaxChildren
	}
	for ctx.Err() == nil {
		//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
		// #nosec G103 -- The synchronous call does not retain either live buffer pointer.
		count, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTBULK, stream.Fd(), uintptr(unsafe.Pointer(&attributes)),
			uintptr(unsafe.Pointer(&proof.page[0])), uintptr(len(proof.page)), unix.FSOPT_ATTR_CMN_EXTENDED, 0)
		runtime.KeepAlive(stream)
		if errno != 0 || count > uintptr(min(remainingRecords, len(proof.page)/bulkHeaderBytes)) {
			return false
		}
		if count == 0 {
			return proof.unmatched == 0
		}
		remainingRecords -= int(count)
		page := proof.page
		for range count {
			if len(page) < bulkHeaderBytes {
				return false
			}
			length := binary.NativeEndian.Uint32(page[:4])
			if length < bulkHeaderBytes || length%8 != 0 || uint64(length) > uint64(len(page)) {
				return false
			}
			if !proof.matchRecord(page[:length], device, manifest, entries, selectedOnly) {
				return false
			}
			page = page[length:]
		}
	}
	return false
}

func (proof *bulkDirectoryProof) matchRecord(record []byte, device uint32, manifest *reuseManifest, entries map[string]Fingerprint, selectedOnly bool) bool {
	common := binary.NativeEndian.Uint32(record[4:8])
	field := bulkHeaderBytes
	if common&unix.ATTR_CMN_ERROR != 0 {
		if len(record) < field+4 || binary.NativeEndian.Uint32(record[field:field+4]) != 0 {
			return false
		}
		field += 4
	}
	if common&bulkNameAttributes != bulkNameAttributes || len(record) < field+8 {
		return false
	}
	nameOffset := binary.NativeEndian.Uint32(record[field : field+4])
	nameLength := binary.NativeEndian.Uint32(record[field+4 : field+8])
	if nameOffset < 8 || nameLength < 2 || uint64(nameOffset)+uint64(nameLength) > uint64(len(record)-field) {
		return false
	}
	nameStart := field + int(nameOffset)
	name := record[nameStart : nameStart+int(nameLength)]
	if name[len(name)-1] != 0 {
		return false
	}
	name = name[:len(name)-1]
	if bytes.IndexByte(name, 0) >= 0 || bytes.IndexByte(name, '/') >= 0 {
		return false
	}
	if bytes.Equal(name, []byte(".git")) {
		return true
	}
	child, expected := proof.remaining[string(name)]
	if !expected {
		return selectedOnly
	}
	if child < 0 {
		return false
	}
	entry := entries[manifest.nodes[child].path]
	field += 8
	if entry.Mode.IsRegular() {
		const fileBytes = 68
		if common&^unix.ATTR_CMN_ERROR != bulkFileAttributes || binary.NativeEndian.Uint32(record[16:20]) != unix.ATTR_FILE_DATALENGTH ||
			nameStart < field+fileBytes || !bulkFileMatches(record[field:field+fileBytes], device, entry) {
			return false
		}
	} else {
		const typeFields = unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE
		if common&typeFields != typeFields || nameStart < field+8 || binary.NativeEndian.Uint32(record[field+4:field+8]) != bulkDirectory {
			return false
		}
	}
	// Directory records prove membership only. The caller opens and checks
	// the real child path using the ordinary identity fences.
	proof.unmatched--
	if selectedOnly {
		// Keep the matched name so duplicate selected records are rejected.
		proof.remaining[string(name)] = ^child
	} else {
		delete(proof.remaining, string(name))
	}
	return true
}

func bulkFileMatches(fields []byte, device uint32, entry Fingerprint) bool {
	if binary.NativeEndian.Uint32(fields[0:4]) != device || binary.NativeEndian.Uint32(fields[4:8]) != bulkRegularFile ||
		binary.NativeEndian.Uint32(fields[44:48])&unix.SF_FIRMLINK != 0 {
		return false
	}
	generation := binary.NativeEndian.Uint32(fields[48:52])
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	modifiedSeconds := int64(binary.NativeEndian.Uint64(fields[24:32]))
	if generation == 0 || modifiedSeconds != entry.Modified.Unix() ||
		binary.NativeEndian.Uint64(fields[32:40]) != uint64(entry.Modified.Nanosecond()) ||
		binary.NativeEndian.Uint32(fields[40:44])&0o7777 != bulkFileMode(entry.Mode) ||
		entry.Size < 0 || binary.NativeEndian.Uint64(fields[60:68]) != uint64(entry.Size) {
		return false
	}
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	bornSeconds := int64(binary.NativeEndian.Uint64(fields[8:16]))
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	bornNanos := int64(binary.NativeEndian.Uint64(fields[16:24]))
	inode := binary.NativeEndian.Uint64(fields[52:60])
	return darwinReuseKey(device, inode, bornSeconds, bornNanos, generation) == entry.ReuseIdentity
}

func bulkFileMode(mode fs.FileMode) uint32 {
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
