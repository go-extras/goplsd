package watch

import (
	"context"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// An alias rules out validating the whole checkout from a manifest. The
// scanner still resolves the link and walks its ancestors. For a disjoint
// subtree, verify the live names and metadata without rebuilding the
// inventory, reopening os.Root values or hashing the revision again.
type bulkDirectoryProof struct {
	page  []byte
	names []string
	// A scanner owns this set for one walk. On fallback, retrying each
	// suffix of the failed path would revisit the same descendants.
	failed map[int]bool
}

type linuxSubtree struct {
	*bulkDirectoryProof
	manifest *reuseManifest
	entries  map[string]Fingerprint
	cutoff   time.Time
}

// The caller checks the binding in the parent and closes a successful
// stream. A failed check always falls back to the ordinary walk.
func (proof *bulkDirectoryProof) openVerifiedDeepChild(ctx context.Context, parent *os.Root, name string, mode fs.FileMode,
	tree *reuseManifest, entries map[string]Fingerprint, index int, cutoff time.Time,
) (*os.File, fs.FileInfo) {
	if tree == nil || !tree.subtrees || tree.nodes[index].alias || tree.nodes[index].notListed || !mode.IsDir() || ctx.Err() != nil || proof.failed[index] {
		return nil, nil
	}
	stream, err := parent.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil
	}
	opened, err := stream.Stat()
	if err == nil && opened.Mode() == mode {
		walk := linuxSubtree{proof, tree, entries, cutoff}
		fd := int(stream.Fd())
		valid := walk.directory(ctx, fd, index, fd, "")
		runtime.KeepAlive(stream)
		if valid {
			return stream, opened
		}
	}
	_ = stream.Close() //nolint:errcheck // Discard the failed proof even if closing its descriptor fails.
	return nil, nil
}

const subtreeDirMask = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_INO | unix.STATX_BTIME | unix.STATX_MTIME | unix.STATX_CTIME | unix.STATX_SIZE

func readSubtreeStat(fd int, name string, stat *unix.Statx_t) bool {
	return unix.Statx(fd, name, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, subtreeDirMask, stat) == nil && stat.Mask&subtreeDirMask == subtreeDirMask
}

func (walk *linuxSubtree) directory(ctx context.Context, fd, index, parent int, name string) bool {
	if walk.verifyDirectory(ctx, fd, index, parent, name) {
		return true
	}
	// Only the failing path unwinds here. Other branches may still use
	// the bulk check when the ordinary walk descends into them.
	if ctx.Err() == nil {
		if walk.failed == nil {
			walk.failed = make(map[int]bool)
		}
		walk.failed[index] = true
	}
	return false
}

func (walk *linuxSubtree) verifyDirectory(ctx context.Context, fd, index, parent int, name string) bool {
	node := walk.manifest.nodes[index]
	entry := walk.entries[node.path]
	var opened unix.Statx_t
	if ctx.Err() != nil || !readSubtreeStat(fd, "", &opened) || uint32(opened.Mode) != unix.S_IFDIR|bulkFileMode(entry.Mode) ||
		linuxDirectoryIdentity(&opened) != entry.DirectoryIdentity || !walk.members(ctx, fd, index) {
		return false
	}
	for child := node.firstChild; child >= 0; child = walk.manifest.nodes[child].nextSibling {
		if ctx.Err() != nil || !walk.child(ctx, fd, int(child)) {
			return false
		}
	}
	var after unix.Statx_t
	return readSubtreeStat(parent, name, &after) && sameSubtreeDirectory(&opened, &after)
}

func sameSubtreeDirectory(a, b *unix.Statx_t) bool {
	return a.Dev_major == b.Dev_major && a.Dev_minor == b.Dev_minor && a.Ino == b.Ino && a.Btime == b.Btime &&
		a.Mode == b.Mode && a.Size == b.Size && a.Mtime == b.Mtime && a.Ctime == b.Ctime
}

// Compare every directory entry, including previously empty directories.
// The manifest links siblings in lexical order. The scratch space can be
// reused by a child as soon as its parent has compared all its names.
func (walk *linuxSubtree) members(ctx context.Context, fd, index int) bool {
	node := walk.manifest.nodes[index]
	if walk.page == nil {
		walk.page = make([]byte, 16<<10)
	}
	walk.names = walk.names[:0]
	for {
		n, err := unix.Getdents(fd, walk.page)
		if err != nil || ctx.Err() != nil {
			return false
		}
		if n == 0 {
			break
		}
		used, _, names := unix.ParseDirent(walk.page[:n], -1, walk.names)
		if used != n || len(names) > int(node.childCount)+1+walk.manifest.skippable() {
			return false
		}
		walk.names = names
	}
	slices.Sort(walk.names)
	child := node.firstChild
	for _, name := range walk.names {
		if name == ".git" {
			continue
		}
		if child >= 0 {
			expected := walk.manifest.nodes[child]
			if name == expected.path[expected.nameOffset:] {
				child = expected.nextSibling
				continue
			}
		}
		if !walk.manifest.skips(index, name) {
			return false
		}
	}
	return child < 0
}

func (walk *linuxSubtree) child(ctx context.Context, parent, index int) bool {
	node := walk.manifest.nodes[index]
	name := node.path[node.nameOffset:]
	if node.directory < 0 {
		return walk.file(parent, name, walk.entries[node.path])
	}
	if node.notListed {
		var stat unix.Statx_t
		return readSubtreeStat(parent, name, &stat) && uint32(stat.Mode) == unix.S_IFDIR|bulkFileMode(walk.entries[node.path].Mode)
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	valid := walk.directory(ctx, fd, index, parent, name)
	return unix.Close(fd) == nil && valid
}

// Use the same stable-file rule as reuseParentCache.validateFile. A recent
// write needs a content check, so let the ordinary walk handle it.
func (walk *linuxSubtree) file(parent int, name string, entry Fingerprint) bool {
	if !entry.Mode.IsRegular() || entry.Modified.After(walk.cutoff) || entry.Size < 0 {
		return false
	}
	const mask = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_MTIME | unix.STATX_SIZE
	var stat unix.Statx_t
	return unix.Statx(parent, name, unix.AT_SYMLINK_NOFOLLOW, mask, &stat) == nil && stat.Mask&mask == mask &&
		uint32(stat.Mode) == unix.S_IFREG|bulkFileMode(entry.Mode) &&
		stat.Size == uint64(entry.Size) && stat.Mtime.Sec == entry.Modified.Unix() && int(stat.Mtime.Nsec) == entry.Modified.Nanosecond()
}
