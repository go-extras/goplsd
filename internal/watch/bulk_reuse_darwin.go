package watch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/gitindex"
)

const (
	bulkMinShallowFiles = 5
	supportsShallowBulk = true

	bulkMaxChildren    = 2048
	bulkSubtreeWork    = 32
	bulkNameAttributes = unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_NAME
	bulkFileAttributes = bulkNameAttributes | unix.ATTR_CMN_DEVID | unix.ATTR_CMN_OBJTYPE |
		unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_MODTIME | unix.ATTR_CMN_ACCESSMASK |
		unix.ATTR_CMN_FLAGS | unix.ATTR_CMN_GEN_COUNT | unix.ATTR_CMN_FILEID
	deepFileAttributes = bulkFileAttributes &^ (unix.ATTR_CMN_CRTIME | unix.ATTR_CMN_GEN_COUNT)
	bulkHeaderBytes    = 24 // Record length and five returned attribute masks.
	bulkRegularFile    = 1  // Darwin VREG.
)

type bulkDirectoryProof struct {
	page           []byte
	remaining      map[string]int
	unmatched      int
	seen           []uint64
	dirDev         []uint32
	dirIno         []uint64
	device         int32
	verifiedDevice bool
	workers        chan *bulkDirectoryProof
	cursors        *checkoutDirectoryCursors
	// equivalentIndex is attach-only evidence from a narrow Git index reader.
	// Ordinary freshness verification leaves both fields empty.
	equivalentRoot  string
	equivalentIndex *gitindex.Index
}

func (proof *bulkDirectoryProof) setDirectoryCursors(cursors *checkoutDirectoryCursors) {
	proof.cursors = cursors
}

// Partial proofs run from the serial inventory walk, so they have no outer
// worker group. Share a bounded set of workers across their large subtrees.
func (proof *bulkDirectoryProof) enableSubtreeWorkers() {
	workers := runtime.GOMAXPROCS(0)
	// These jobs wait in directory syscalls. On wider hosts, extra jobs
	// keep workers available when another subtree is waiting for its children.
	if workers > 16 {
		workers = 32
	}
	count := workers - 1
	if count <= 0 {
		return
	}
	proof.workers = make(chan *bulkDirectoryProof, count)
	for range count {
		proof.workers <- &bulkDirectoryProof{workers: proof.workers, cursors: proof.cursors}
	}
}

// Prove normal sibling subtrees concurrently from their live parent. The
// inventory itself is updated only by the caller, after each proof returns.
func (s *scanner) walkBulkRoot(directory *os.Root, opened fs.FileInfo, logical, physical string,
	ancestors []fs.FileInfo, forced bool,
) (bool, error) {
	if s.bulk.workers == nil || forced || len(ancestors) != 0 || logical != physical || len(s.filters) != 0 {
		return false, nil
	}
	type result struct {
		name    string
		index   int
		matched bool
		worker  *bulkDirectoryProof
	}
	results := make(chan result, cap(s.bulk.workers))
	var group sync.WaitGroup
	parents := []fs.FileInfo{opened}
	walk := func(name string) error {
		return s.walk(directory, name, filepath.Join(logical, name), filepath.Join(physical, name), parents, false, 0)
	}
	accept := func(r result) error {
		if r.matched {
			return s.retainVerifiedSubtree(r.index)
		}
		return walk(r.name)
	}
	err := readDirectory(directory, func(name string) error {
		if name == ".git" {
			return nil
		}
		select {
		case r := <-results:
			s.bulk.workers <- r.worker
			if err := accept(r); err != nil {
				return err
			}
		default:
		}
		index, found := s.bulkSubtreeIndex(filepath.Join(logical, name))
		if !found || s.subtrees.nodes[index].subtreeSize < bulkSubtreeWork {
			return walk(name)
		}
		select {
		case worker := <-s.bulk.workers:
			group.Go(func() {
				info, err := directory.Lstat(name)
				ok := err == nil && info.Mode() == s.previous[s.subtrees.nodes[index].path].Mode &&
					!os.SameFile(opened, info) && s.verifyBulkSubtree(directory, name, info, index, worker)
				results <- result{name, index, ok, worker}
			})
			return nil
		default:
			return walk(name)
		}
	})
	group.Wait()
	close(results)
	for r := range results {
		s.bulk.workers <- r.worker
		if err == nil {
			err = accept(r)
		}
	}
	return true, err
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
	for range 2 {
		stream, err := directory.Open(".")
		if err != nil {
			return false
		}
		// #nosec G115 -- negative Darwin device IDs were rejected above.
		valid := proof.readShallowSelection(ctx, stream, uint32(stat.Dev), manifest, entries, files)
		if stream.Close() != nil || !valid {
			return false
		}
	}
	return true
}

func (proof *bulkDirectoryProof) readShallowSelection(ctx context.Context, stream *os.File, device uint32,
	manifest *reuseManifest, entries map[string]Fingerprint, files []int,
) bool {
	if proof.page == nil {
		proof.page = make([]byte, 64<<10)
		proof.remaining = make(map[string]int)
	}
	for _, index := range files {
		proof.remaining[filepath.Base(manifest.nodes[index].path)] = index
	}
	valid := proof.read(ctx, stream, device, manifest, entries)
	clear(proof.remaining)
	return valid
}

func (proof *bulkDirectoryProof) read(ctx context.Context, stream *os.File, device uint32,
	manifest *reuseManifest, entries map[string]Fingerprint,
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
	remainingRecords := bulkMaxChildren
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
			if !proof.matchRecord(page[:length], device, manifest, entries) {
				return false
			}
			page = page[length:]
		}
	}
	return false
}

func (proof *bulkDirectoryProof) matchRecord(record []byte, device uint32, manifest *reuseManifest, entries map[string]Fingerprint) bool {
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
	if nameOffset < 8 || nameLength < 2 || int64(nameOffset)+int64(nameLength) > int64(len(record)-field) {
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
		return true
	}
	if child < 0 {
		return false
	}
	entry := entries[manifest.nodes[child].path]
	field += 8
	const fileBytes = 68
	if !entry.Mode.IsRegular() || common&^unix.ATTR_CMN_ERROR != bulkFileAttributes ||
		binary.NativeEndian.Uint32(record[16:20]) != unix.ATTR_FILE_DATALENGTH ||
		nameStart < field+fileBytes || !bulkFileMatches(record[field:field+fileBytes], device, entry) {
		return false
	}
	// The complement marks this file as seen and detects a duplicate record.
	proof.remaining[string(name)] = ^child
	proof.unmatched--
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
	// #nosec G115 -- time.Time.Nanosecond returns a value in [0, 999999999].
	expectedNanos := uint64(entry.Modified.Nanosecond())
	if generation == 0 || modifiedSeconds != entry.Modified.Unix() ||
		binary.NativeEndian.Uint64(fields[32:40]) != expectedNanos ||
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

// matchesDeepTree keeps one directory descriptor for both the APFS bulk cursor
// and recursive child opens. The portable authority remains responsible for
// opening the partition root. Nested directories no longer need one os.Root
// descriptor plus a second stream descriptor merely to enumerate attributes.
func (proof *bulkDirectoryProof) matchesDeepTree(ctx context.Context, directory *os.Root, opened fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	if ctx.Err() != nil || !proof.canMatchDeep(manifest, index) {
		return false
	}
	stream, err := directory.Open(".")
	if err != nil {
		return false
	}
	streamInfo, err := stream.Stat()
	valid := err == nil && os.SameFile(opened, streamInfo) && proof.matchDeepStream(ctx, stream, streamInfo, manifest, entries, index, cutoff, nil)
	return stream.Close() == nil && valid
}

// openVerifiedDeepChild opens an anchored child directly as the bulk cursor.
// On success the caller owns the stream and must keep it open through the
// final Lstat so the inode cannot be recycled before checking the binding.
func (proof *bulkDirectoryProof) openVerifiedDeepChild(ctx context.Context, parent *os.Root, name string, mode fs.FileMode,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) (*os.File, fs.FileInfo) {
	if ctx.Err() != nil || !proof.canMatchDeep(manifest, index) {
		return nil, nil
	}
	stream, err := parent.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil
	}
	opened, err := stream.Stat()
	if err == nil && opened.Mode() == mode && opened.IsDir() &&
		proof.matchDeepStream(ctx, stream, opened, manifest, entries, index, cutoff, nil) {
		return stream, opened
	}
	//nolint:errcheck // The proof already failed, and the stream is never reused.
	_ = stream.Close()
	return nil, nil
}

func (proof *bulkDirectoryProof) matchDeepStream(ctx context.Context, stream *os.File, opened fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time, verifyBinding func() bool,
) bool {
	if proof.page == nil {
		proof.page = make([]byte, 64<<10)
	}
	if len(proof.seen) < (len(manifest.nodes)+63)/64 {
		proof.seen = make([]uint64, (len(manifest.nodes)+63)/64)
	}
	if len(proof.dirDev) < manifest.directories {
		proof.dirDev = make([]uint32, manifest.directories)
		proof.dirIno = make([]uint64, manifest.directories)
	}
	clear(proof.seen)
	proof.verifiedDevice = false
	return proof.walkDeep(ctx, stream, opened, manifest, entries, index, cutoff, verifyBinding)
}

func (proof *bulkDirectoryProof) walkDeep(ctx context.Context, directory *os.File, opened fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time, verifyBinding func() bool,
) bool {
	if !proof.verifyDeepFilesystem(directory, opened) {
		return false
	}
	if manifest.subtrees {
		identity, err := directoryIdentity(nil, opened)
		if err != nil || identity != entries[manifest.nodes[index].path].DirectoryIdentity {
			return false
		}
	}
	if !proof.readDeep(ctx, directory, manifest, entries, index, cutoff) {
		return false
	}
	if !proof.walkDeepChildren(ctx, directory, manifest, entries, index, cutoff) {
		return false
	}
	if verifyBinding != nil {
		return verifyBinding()
	}
	after, err := directory.Stat()
	return err == nil && sameDeepDirectoryFence(opened, after)
}

// The parent enumeration binds each retained child descriptor by device and
// inode. Fence the parent's namespace through the end of its child proofs,
// including changes whose modification time was explicitly restored.
func sameDeepDirectoryFence(opened, after fs.FileInfo) bool {
	beforeStat, beforeOK := opened.Sys().(*syscall.Stat_t)
	afterStat, afterOK := after.Sys().(*syscall.Stat_t)
	return beforeOK && afterOK && os.SameFile(opened, after) && after.Mode() == opened.Mode() &&
		after.Size() == opened.Size() && after.ModTime().Equal(opened.ModTime()) && beforeStat.Ctimespec == afterStat.Ctimespec
}

func (proof *bulkDirectoryProof) verifyDeepFilesystem(directory *os.File, opened fs.FileInfo) bool {
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if proof.verifiedDevice {
		return proof.device == stat.Dev
	}
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(directory.Fd()), &filesystem); err != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		return false
	}
	proof.device, proof.verifiedDevice = stat.Dev, true
	return true
}

func (proof *bulkDirectoryProof) walkDeepChildren(ctx context.Context, parent *os.File,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	if proof.workers == nil || manifest.nodes[index].subtreeSize < 2*bulkSubtreeWork {
		for child := manifest.nodes[index].firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
			if entries[manifest.nodes[child].path].Mode.IsDir() &&
				!proof.walkDeepChild(ctx, parent, manifest, entries, int(child), cutoff, proof) {
				return false
			}
		}
		return true
	}
	var work sync.WaitGroup
	var failed atomic.Bool
	for child := manifest.nodes[index].firstChild; child >= 0 && !failed.Load(); child = manifest.nodes[child].nextSibling {
		entry := entries[manifest.nodes[child].path]
		if !entry.Mode.IsDir() {
			continue
		}
		if manifest.nodes[child].subtreeSize >= bulkSubtreeWork {
			select {
			case worker := <-proof.workers:
				index := int(child)
				work.Go(func() {
					defer func() { proof.workers <- worker }()
					if !proof.walkDeepChild(ctx, parent, manifest, entries, index, cutoff, worker) {
						failed.Store(true)
					}
				})
				continue
			default:
			}
		}
		if !proof.walkDeepChild(ctx, parent, manifest, entries, int(child), cutoff, proof) {
			failed.Store(true)
		}
	}
	work.Wait()
	return !failed.Load()
}

func (proof *bulkDirectoryProof) walkDeepChild(ctx context.Context, parent *os.File,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time, worker *bulkDirectoryProof,
) bool {
	if ctx.Err() != nil || !proof.canMatchDeep(manifest, index) {
		return false
	}
	child := manifest.nodes[index]
	name := child.path[child.nameOffset:]
	// The bulk record can describe the vnode covered by a mount. Recheck
	// the live name before accepting a proof made with a parked descriptor.
	// Keeping the descriptor open prevents its inode from being recycled.
	nested, opened := proof.cursors.take(child.path)
	reused := nested != nil
	var verifyBinding func() bool
	if reused {
		// The live-name stat proves the same metadata as a descriptor
		// stat once it has reestablished the identity of the open vnode.
		verifyBinding = func() bool { return sameCheckoutCursorBinding(parent, name, opened) }
	} else {
		var err error
		nested, opened, err = openBulkDirectory(parent, name)
		if err != nil {
			return false
		}
	}
	valid := opened.Mode() == entries[child.path].Mode && proof.sameDeepDirectory(child.directory, opened)
	if valid && worker == proof {
		valid = worker.walkDeep(ctx, nested, opened, manifest, entries, index, cutoff, verifyBinding)
	} else if valid {
		valid = worker.matchDeepStream(ctx, nested, opened, manifest, entries, index, cutoff, verifyBinding)
	}
	if valid && ctx.Err() == nil && proof.cursors.retain(child.path, nested, opened, reused) {
		return true
	}
	if reused {
		retainedCheckoutCursors.Add(-1)
	}
	return nested.Close() == nil && valid
}

func sameCheckoutCursorBinding(parent *os.File, name string, opened fs.FileInfo) bool {
	stat, ok := opened.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	var current unix.Stat_t
	return unix.Fstatat(int(parent.Fd()), name, &current, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		current.Dev == stat.Dev && current.Ino == stat.Ino && current.Mode == stat.Mode && current.Size == stat.Size &&
		current.Mtim.Sec == stat.Mtimespec.Sec && current.Mtim.Nsec == stat.Mtimespec.Nsec &&
		current.Ctim.Sec == stat.Ctimespec.Sec && current.Ctim.Nsec == stat.Ctimespec.Nsec
}

func openBulkDirectory(parent *os.File, name string) (*os.File, fs.FileInfo, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	directory := os.NewFile(uintptr(fd), name)
	info, err := directory.Stat()
	if err != nil || !info.IsDir() {
		return nil, nil, errors.Join(err, fs.ErrInvalid, directory.Close())
	}
	return directory, info, nil
}

func (proof *bulkDirectoryProof) readDeep(ctx context.Context, stream *os.File, manifest *reuseManifest,
	entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	attributes := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  deepFileAttributes | unix.ATTR_CMN_ERROR,
		Fileattr:    unix.ATTR_FILE_DATALENGTH,
	}
	node := manifest.nodes[index]
	matched := 0
	remainingRecords := int(node.childCount) + 1 // The deep scanner omits only .git.
	for ctx.Err() == nil {
		//nolint:staticcheck // Use the documented Darwin ABI without requiring cgo.
		// #nosec G103 -- The synchronous call retains neither request nor result pointers.
		count, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTBULK, stream.Fd(), uintptr(unsafe.Pointer(&attributes)),
			uintptr(unsafe.Pointer(&proof.page[0])), uintptr(len(proof.page)), unix.FSOPT_ATTR_CMN_EXTENDED, 0)
		runtime.KeepAlive(stream)
		if errno != 0 || count > uintptr(min(remainingRecords, len(proof.page)/bulkHeaderBytes)) {
			return false
		}
		if count == 0 {
			return matched == int(node.childCount)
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
			record := page[:length]
			page = page[length:]
			name, field, common, ok := deepRecordName(record)
			if !ok {
				return false
			}
			if bytes.Equal(name, []byte(".git")) {
				continue
			}
			child, ok := deepChild(manifest, index, name)
			if !ok || proof.deepSeen(child) {
				return false
			}
			entry := entries[manifest.nodes[child].path]
			if !deepRecordMatches(record, field, common, entry, cutoff) {
				return false
			}
			if entry.Mode.IsDir() {
				directory := manifest.nodes[child].directory
				proof.dirDev[directory] = binary.NativeEndian.Uint32(record[field : field+4])
				proof.dirIno[directory] = binary.NativeEndian.Uint64(record[field+32 : field+40])
			}
			proof.deepMark(child)
			matched++
		}
	}
	return false
}

func deepRecordName(record []byte) ([]byte, int, uint32, bool) {
	common := binary.NativeEndian.Uint32(record[4:8])
	field := bulkHeaderBytes
	if common&unix.ATTR_CMN_ERROR != 0 {
		if len(record) < field+4 || binary.NativeEndian.Uint32(record[field:field+4]) != 0 {
			return nil, 0, 0, false
		}
		field += 4
	}
	if common&bulkNameAttributes != bulkNameAttributes || len(record) < field+8 {
		return nil, 0, 0, false
	}
	offset := binary.NativeEndian.Uint32(record[field : field+4])
	length := binary.NativeEndian.Uint32(record[field+4 : field+8])
	// #nosec G115 -- the available record tail is non-negative and bounded by the 64 KiB page.
	if offset < 8 || length < 2 || uint64(offset)+uint64(length) > uint64(len(record)-field) {
		return nil, 0, 0, false
	}
	start := field + int(offset)
	name := record[start : start+int(length)]
	if name[len(name)-1] != 0 || bytes.IndexByte(name[:len(name)-1], 0) >= 0 || bytes.IndexByte(name, '/') >= 0 {
		return nil, 0, 0, false
	}
	return name[:len(name)-1], field + 8, common, true
}

func deepChild(manifest *reuseManifest, parent int, name []byte) (int, bool) {
	node := manifest.nodes[parent]
	if node.childCount == 0 {
		return 0, false
	}
	start, count := int(node.childStart), int(node.childCount)
	position, found := slices.BinarySearchFunc(manifest.children[start:start+count], name, func(index int32, target []byte) int {
		child := manifest.nodes[index]
		return compareDeepName(child.path[child.nameOffset:], target)
	})
	if !found {
		return 0, false
	}
	return int(manifest.children[start+position]), true
}

func compareDeepName(value string, target []byte) int {
	limit := min(len(value), len(target))
	for index := range limit {
		if value[index] < target[index] {
			return -1
		}
		if value[index] > target[index] {
			return 1
		}
	}
	return len(value) - len(target)
}

func deepRecordMatches(record []byte, field int, common uint32, entry Fingerprint, cutoff time.Time) bool {
	const commonBytes = 40
	if common&^unix.ATTR_CMN_ERROR != deepFileAttributes || len(record) < field+commonBytes ||
		binary.NativeEndian.Uint32(record[field+28:field+32])&unix.SF_FIRMLINK != 0 {
		return false
	}
	objectType := binary.NativeEndian.Uint32(record[field+4 : field+8])
	mode := binary.NativeEndian.Uint32(record[field+24 : field+28])
	if mode&0o7777 != bulkFileMode(entry.Mode) {
		return false
	}
	if entry.Mode.IsDir() {
		return objectType == 2 // Darwin VDIR.
	}
	if !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || objectType != bulkRegularFile ||
		binary.NativeEndian.Uint32(record[16:20]) != unix.ATTR_FILE_DATALENGTH || len(record) < field+48 {
		return false
	}
	// #nosec G115 -- Darwin timespec seconds use a signed int64 bit representation.
	modifiedSeconds := int64(binary.NativeEndian.Uint64(record[field+8 : field+16]))
	modifiedNanos := binary.NativeEndian.Uint64(record[field+16 : field+24])
	size := binary.NativeEndian.Uint64(record[field+40 : field+48])
	// #nosec G115 -- time.Time.Nanosecond returns a value in [0, 999999999].
	return !entry.Modified.After(cutoff) && entry.Size >= 0 && size == uint64(entry.Size) &&
		modifiedSeconds == entry.Modified.Unix() && modifiedNanos == uint64(entry.Modified.Nanosecond())
}

func (proof *bulkDirectoryProof) deepSeen(index int) bool {
	return proof.seen[index/64]&(uint64(1)<<uint(index%64)) != 0
}

func (proof *bulkDirectoryProof) deepMark(index int) {
	proof.seen[index/64] |= uint64(1) << uint(index%64)
}

func (*bulkDirectoryProof) canMatchDeep(manifest *reuseManifest, index int) bool {
	node := manifest.nodes[index]
	return node.childCount <= bulkMaxChildren && (node.childCount == 0 || node.childStart >= 0)
}

func (proof *bulkDirectoryProof) sameDeepDirectory(index int32, info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Dev >= 0 && uint32(stat.Dev) == proof.dirDev[index] && stat.Ino == proof.dirIno[index]
}
