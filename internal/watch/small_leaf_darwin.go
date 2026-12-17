package watch

import (
	"context"
	"encoding/binary"
	"time"

	"golang.org/x/sys/unix"
)

const (
	leafCommon          = shallowAttributes | unix.ATTR_CMN_ACCESSMASK | unix.ATTR_CMN_NAME
	dirEntryCount       = 0x2   // ATTR_DIR_ENTRYCOUNT in Darwin sys/attr.h.
	noSymlinkComponents = 0x800 // AT_SYMLINK_NOFOLLOW_ANY in Darwin sys/fcntl.h.
	maxLeafFiles        = 16
)

func smallLeaf(node reuseManifestNode) bool {
	return node.directory >= 0 && node.childCount > 0 && node.childCount <= maxLeafFiles && node.subtreeSize == 1+node.childCount
}

// Request the larger record only for parents that can use it. Aliased
// subtrees and parked cursors retain their descriptor-based proofs.
func (proof *bulkDirectoryProof) checkLeaves(tree *reuseManifest, index int) bool {
	if tree.subtrees || proof.cursors != nil || !proof.verifiedDevice || proof.device < 0 {
		return false
	}
	for i := tree.nodes[index].firstChild; i >= 0; i = tree.nodes[i].nextSibling {
		if smallLeaf(tree.nodes[i]) {
			return true
		}
	}
	return false
}

// A directory generation only proves membership. Stat every file relative
// to the same parent and reject symlinks in either component. The parent
// stays open and fenced until all its children have been verified.
func (proof *bulkDirectoryProof) matchLeaf(ctx context.Context, parent int, tree *reuseManifest,
	entries map[string]Fingerprint, index int, fields []byte, cutoff time.Time,
) bool {
	node := tree.nodes[index]
	if !smallLeaf(node) || !proof.leafMembership(fields, entries[node.path], node.childCount) {
		return false
	}
	name := node.path[node.nameOffset:]
	// A bulk record can describe the vnode under a mount. Check the live
	// binding both before and after the lookups, including its change time.
	var before, after unix.Stat_t
	if unix.Fstatat(parent, name, &before, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		before.Dev != proof.device || before.Ino != binary.NativeEndian.Uint64(fields[72:]) ||
		uint32(before.Mode) != binary.NativeEndian.Uint32(fields[56:]) ||
		before.Btim != leafTime(fields[8:]) || before.Mtim != leafTime(fields[24:]) || before.Ctim != leafTime(fields[40:]) {
		return false
	}
	for child := node.firstChild; child >= 0; child = tree.nodes[child].nextSibling {
		f := tree.nodes[child]
		if ctx.Err() != nil || f.directory >= 0 ||
			!proof.matchLeafFile(parent, f.path[node.nameOffset:], entries[f.path], cutoff) {
			return false
		}
	}
	return unix.Fstatat(parent, name, &after, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		before.Dev == after.Dev && before.Ino == after.Ino && before.Mode == after.Mode &&
		before.Size == after.Size && before.Btim == after.Btim && before.Mtim == after.Mtim && before.Ctim == after.Ctim
}

// The fixed-width attributes in a Darwin bulk record use four-byte packing.
// The generation, device, inode and birth time must identify the directory
// whose exact names were enumerated by the original scan.
func (proof *bulkDirectoryProof) leafMembership(fields []byte, entry Fingerprint, count int32) bool {
	r := binary.NativeEndian
	const access = unix.R_OK | unix.X_OK
	gen := r.Uint32(fields[64:])
	if gen == 0 || r.Uint32(fields[68:])&access != access || int64(r.Uint32(fields[80:])) != int64(count) {
		return false
	}
	dev, ino := r.Uint32(fields), r.Uint64(fields[72:])
	birth := leafTime(fields[8:])
	return int64(dev) == int64(proof.device) && darwinReuseKey(dev, ino, birth.Sec, birth.Nsec, gen) == entry.ReuseIdentity
}

func (proof *bulkDirectoryProof) matchLeafFile(parent int, path string, entry Fingerprint, cutoff time.Time) bool {
	if !entry.Mode.IsRegular() || entry.HeaderBytes != 0 || entry.Modified.After(cutoff) || entry.Size < 0 {
		return false
	}
	var current unix.Stat_t
	return unix.Fstatat(parent, path, &current, noSymlinkComponents|unix.AT_SYMLINK_NOFOLLOW) == nil &&
		current.Dev == proof.device && current.Flags&unix.SF_FIRMLINK == 0 && uint32(current.Mode) == unix.S_IFREG|bulkFileMode(entry.Mode) &&
		current.Size == entry.Size && current.Mtim.Sec == entry.Modified.Unix() && current.Mtim.Nsec == int64(entry.Modified.Nanosecond())
}

func leafTime(p []byte) unix.Timespec {
	// #nosec G115 -- Preserve the signed Darwin timespec fields.
	return unix.Timespec{Sec: int64(binary.NativeEndian.Uint64(p)), Nsec: int64(binary.NativeEndian.Uint64(p[8:]))}
}
