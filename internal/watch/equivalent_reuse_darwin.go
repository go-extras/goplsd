package watch

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/gitindex"
	"github.com/go-extras/goplsd/internal/safefs"
)

func equivalentNativeSupported() bool { return true }

// scanEquivalentNative is the APFS attach fast path. It enumerates the exact
// target tree in bulk, captures target-local metadata, and borrows only content
// digests from the independently attested sibling snapshot.
func scanEquivalentNative(ctx context.Context, options Options, previous Snapshot, fromRoot, toRoot string, targetIndex *gitindex.Index) (_ Snapshot, _ bool, resultErr error) {
	if len(options.Roots) != 1 || filepath.Clean(options.Roots[0]) != filepath.Clean(toRoot) ||
		len(options.ShallowRoots) != 0 || len(options.ExcludedRoots) != 0 || !options.unfilteredProofs() ||
		len(options.GoCandidates) != 0 || previous.HasAliases {
		return Snapshot{}, false, nil
	}
	pinned, err := Pin(options)
	if err != nil {
		return Snapshot{}, true, err
	}
	if len(previous.Entries) > pinned.MaxFiles || previous.Bytes > pinned.MaxBytes {
		return Snapshot{}, false, nil
	}
	rebased, ok := rebaseEquivalentSnapshot(previous, fromRoot, toRoot)
	if !ok || slices.ContainsFunc(previous.notListed, func(directory string) bool { return !hiddenDirectory(directory) }) {
		// A checkout nested in one worktree says nothing about the other.
		return Snapshot{}, false, nil
	}
	rebased = PrepareReuse(pinned, rebased)
	manifest := rebased.reuseTree
	if manifest == nil || len(manifest.roots) != 1 {
		return Snapshot{}, false, nil
	}
	rootIndex := manifest.roots[0]
	if manifest.nodes[rootIndex].path != filepath.Clean(toRoot) || int(manifest.nodes[rootIndex].subtreeSize) != len(manifest.nodes) {
		return Snapshot{}, false, nil
	}
	binding := pinned.bindings[filepath.Clean(toRoot)]
	root, err := openScanRoot(filepath.Clean(toRoot), binding)
	if err != nil {
		return Snapshot{}, true, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.root.Close()) }()
	opened, err := root.root.Stat(".")
	if err != nil {
		return Snapshot{}, true, err
	}
	proof := bulkDirectoryProof{page: make([]byte, 64<<10), equivalentRoot: filepath.Clean(toRoot), equivalentIndex: targetIndex}
	if !proof.cloneEquivalentTree(ctx, root.root, opened, manifest, rebased.Entries, rootIndex, time.Now().Add(-sourceModTimeCutoff)) {
		return Snapshot{}, false, nil
	}
	hashedBytes, reusedBytes := int64(0), previous.Bytes
	if targetIndex != nil {
		if !validateEquivalentContent(ctx, root.root, filepath.Clean(toRoot), manifest, rebased.Entries) {
			return Snapshot{}, false, nil
		}
		hashedBytes, reusedBytes = previous.Bytes, 0
	}
	if !validateReuseExplicit(ctx, pinned, rebased.Entries) {
		return Snapshot{}, false, nil
	}
	for path, expected := range pinned.bindings {
		checked, checkErr := checkPinnedPath(path, expected)
		if checkErr != nil || !checked {
			return Snapshot{}, false, nil
		}
	}
	roots := make(map[string]RootIdentity, len(pinned.Roots)+len(pinned.IdentityRoots))
	for _, path := range slices.Concat(pinned.Roots, pinned.IdentityRoots) {
		path = filepath.Clean(path)
		expected := pinned.bindings[path]
		roots[path] = RootIdentity{Physical: expected.physical, Info: expected.info}
	}
	return Snapshot{Entries: rebased.Entries, Revision: reuseRevision(nil, manifest, rebased.Entries), Bytes: previous.Bytes,
		HashedBytes: hashedBytes, ReusedBytes: reusedBytes, Roots: roots, reuseTree: manifest, notListed: rebased.notListed, hidden: rebased.hidden}, true, nil
}

// validateEquivalentContent prevents Git clean/smudge, EOL, encoding, or other
// checkout transformations from making equal blob IDs describe different
// working-tree bytes. The APFS walk establishes target membership and metadata;
// this final pass binds every borrowed digest to the target file itself.
func validateEquivalentContent(ctx context.Context, root *os.Root, rootPath string, manifest *reuseManifest, entries map[string]Fingerprint) bool {
	workers := min(maximumParallelReuseWorkers, runtime.GOMAXPROCS(0), len(manifest.nodes))
	if workers == 0 {
		return ctx.Err() == nil
	}
	jobs := make(chan int)
	var valid atomic.Bool
	valid.Store(true)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			buffer := make([]byte, 32<<10)
			for index := range jobs {
				if !valid.Load() || ctx.Err() != nil {
					continue
				}
				node := manifest.nodes[index]
				entry := entries[node.path]
				if !entry.Mode.IsRegular() {
					continue
				}
				relative, err := filepath.Rel(rootPath, node.path)
				if err != nil || !filepath.IsLocal(relative) {
					valid.Store(false)
					continue
				}
				before, err := root.Lstat(relative)
				if err != nil || before.Mode() != entry.Mode || before.Size() != entry.Size || !before.ModTime().Equal(entry.Modified) {
					valid.Store(false)
					continue
				}
				if entry.NotRead() {
					continue
				}
				digest, after, err := safefs.HashObservedFile(ctx, root, relative, before, entry.Size, buffer)
				if err != nil || digest != entry.Digest || after.Mode() != entry.Mode || after.Size() != entry.Size ||
					!after.ModTime().Equal(entry.Modified) {
					valid.Store(false)
				}
			}
		})
	}
	for index := range manifest.nodes {
		if !valid.Load() || ctx.Err() != nil {
			break
		}
		jobs <- index
	}
	close(jobs)
	group.Wait()
	return valid.Load() && ctx.Err() == nil
}

func (proof *bulkDirectoryProof) cloneEquivalentTree(ctx context.Context, directory *os.Root, opened fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	if ctx.Err() != nil || !proof.canMatchDeep(manifest, index) {
		return false
	}
	if len(proof.seen) < (len(manifest.nodes)+63)/64 {
		proof.seen = make([]uint64, (len(manifest.nodes)+63)/64)
	}
	if len(proof.dirDev) < manifest.directories {
		proof.dirDev = make([]uint32, manifest.directories)
		proof.dirIno = make([]uint64, manifest.directories)
	}
	stream, err := directory.Open(".")
	if err != nil {
		return false
	}
	streamInfo, err := stream.Stat()
	valid := err == nil && os.SameFile(opened, streamInfo) && proof.walkEquivalent(ctx, stream, streamInfo, manifest, entries, index, cutoff)
	return stream.Close() == nil && valid
}

func (proof *bulkDirectoryProof) walkEquivalent(ctx context.Context, directory *os.File, opened fs.FileInfo,
	manifest *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	current := entries[manifest.nodes[index].path]
	identity, err := directoryIdentity(nil, opened)
	if err != nil {
		return false
	}
	current.Mode, current.DirectoryIdentity = opened.Mode(), identity
	current.ReuseIdentity, _ = contentReuseIdentity(manifest.nodes[index].path, opened)
	entries[manifest.nodes[index].path] = current
	if !proof.readEquivalent(ctx, directory, manifest, entries, index, cutoff) {
		return false
	}
	node := manifest.nodes[index]
	for child := node.firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
		if manifest.nodes[child].directory < 0 || manifest.nodes[child].notListed {
			continue
		}
		childNode := manifest.nodes[child]
		entry := entries[childNode.path]
		nested, childInfo, openErr := openBulkDirectory(int(directory.Fd()), childNode.path[childNode.nameOffset:])
		if openErr != nil || childInfo.Mode() != entry.Mode || !proof.sameDeepDirectory(childNode.directory, childInfo) ||
			!proof.walkEquivalent(ctx, nested, childInfo, manifest, entries, int(child), cutoff) {
			if nested != nil {
				if nested.Close() != nil {
					return false
				}
			}
			return false
		}
		if nested.Close() != nil {
			return false
		}
	}
	after, statErr := directory.Stat()
	return statErr == nil && os.SameFile(opened, after) && after.Mode() == opened.Mode() &&
		after.Size() == opened.Size() && after.ModTime().Equal(opened.ModTime())
}

func (proof *bulkDirectoryProof) readEquivalent(ctx context.Context, stream *os.File, manifest *reuseManifest,
	entries map[string]Fingerprint, index int, cutoff time.Time,
) bool {
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(stream.Fd()), &filesystem); err != nil || unix.ByteSliceToString(filesystem.Fstypename[:]) != "apfs" {
		return false
	}
	attributes := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr: bulkFileAttributes | unix.ATTR_CMN_ERROR, Fileattr: unix.ATTR_FILE_DATALENGTH}
	node := manifest.nodes[index]
	matched, remainingRecords := 0, int(node.childCount)+1+manifest.skippable()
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
			if string(name) == ".git" {
				continue
			}
			child, found := deepChild(manifest, index, name)
			if !found && manifest.skips(index, string(name)) {
				continue
			}
			if !found || proof.deepSeen(child) || !proof.captureEquivalentRecord(record, field, common, manifest, entries, child, cutoff) {
				return false
			}
			proof.deepMark(child)
			matched++
		}
	}
	return false
}

func (proof *bulkDirectoryProof) captureEquivalentRecord(record []byte, field int, common uint32,
	manifest *reuseManifest, entries map[string]Fingerprint, child int, cutoff time.Time,
) bool {
	const commonBytes = 60
	entry := entries[manifest.nodes[child].path]
	if entry.Mode.IsDir() != (manifest.nodes[child].directory >= 0) ||
		common&^unix.ATTR_CMN_ERROR != bulkFileAttributes || len(record) < field+commonBytes ||
		binary.NativeEndian.Uint32(record[field+44:field+48])&unix.SF_FIRMLINK != 0 ||
		binary.NativeEndian.Uint32(record[field+40:field+44])&0o7777 != bulkFileMode(entry.Mode) {
		return false
	}
	device := binary.NativeEndian.Uint32(record[field : field+4])
	objectType := binary.NativeEndian.Uint32(record[field+4 : field+8])
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	bornSeconds := int64(binary.NativeEndian.Uint64(record[field+8 : field+16]))
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	bornNanos := int64(binary.NativeEndian.Uint64(record[field+16 : field+24]))
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	modifiedSeconds := int64(binary.NativeEndian.Uint64(record[field+24 : field+32]))
	// #nosec G115 -- The signed Darwin timespec fields retain their bit patterns.
	modifiedNanos := int64(binary.NativeEndian.Uint64(record[field+32 : field+40]))
	generation := binary.NativeEndian.Uint32(record[field+48 : field+52])
	inode := binary.NativeEndian.Uint64(record[field+52 : field+60])
	if entry.Mode.IsDir() {
		if objectType != 2 {
			return false
		}
		if manifest.nodes[child].notListed {
			return true
		}
		directory := manifest.nodes[child].directory
		proof.dirDev[directory], proof.dirIno[directory] = device, inode
		entry.DirectoryIdentity = fmt.Sprintf("%x:%x:%d:%d", device, inode, bornSeconds, bornNanos)
		entry.ReuseIdentity = darwinReuseKey(device, inode, bornSeconds, bornNanos, generation)
		entries[manifest.nodes[child].path] = entry
		return true
	}
	if !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || objectType != bulkRegularFile ||
		binary.NativeEndian.Uint32(record[16:20]) != unix.ATTR_FILE_DATALENGTH || len(record) < field+68 || entry.Size < 0 ||
		binary.NativeEndian.Uint64(record[field+60:field+68]) != uint64(entry.Size) {
		return false
	}
	modified := time.Unix(modifiedSeconds, modifiedNanos)
	if modified.After(cutoff) {
		return false
	}
	if proof.equivalentIndex != nil {
		relative, err := filepath.Rel(proof.equivalentRoot, manifest.nodes[child].path)
		if err != nil || !filepath.IsLocal(relative) {
			return false
		}
		indexed, found := proof.equivalentIndex.Find(filepath.ToSlash(relative))
		if !found || !indexed.Matches(entry.Size, entry.Mode, modified) {
			return false
		}
	}
	entry.Modified = modified
	if entry.NotRead() {
		entries[manifest.nodes[child].path] = entry
		return true
	}
	entry.ReuseIdentity = darwinReuseKey(device, inode, bornSeconds, bornNanos, generation)
	entries[manifest.nodes[child].path] = entry
	return true
}
