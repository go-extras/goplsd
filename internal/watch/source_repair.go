package watch

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/go-extras/goplsd/internal/safefs"
)

const maximumRepairBytes = 1 << 20

type reuseRepair struct {
	path        string
	fingerprint Fingerprint
}

type reuseRepairHints struct {
	file, directory atomic.Pointer[reuseRepair]
	allowDirectory  bool
	remainingBytes  int64 // bytes available in addition to the size of the replaced file
}

// noteFileRepair records a bounded input for a separate, complete proof.
func (c *reuseParentCache) noteFileRepair(ctx context.Context, parent *os.Root, name, path string, info fs.FileInfo, previous Fingerprint) {
	if c.repairHint == nil || c.repairHint.file.Load() != nil || len(c.options.Roots) != 1 ||
		!Within(c.options.Roots[0], path) || filepath.Ext(path) != ".go" ||
		previous.HeaderBytes != 0 || !info.Mode().IsRegular() || info.Mode() != previous.Mode ||
		previous.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		return
	}
	budget := min(int64(maximumRepairBytes), c.repairHint.remainingBytes+previous.Size)
	if info.Size() > budget {
		return
	}
	before, ok := c.contentReuseIdentity(path, info)
	if !ok {
		return
	}
	digest, after, err := safefs.HashObservedFile(ctx, parent, name, info, budget, c.buffer[:])
	if err != nil || !os.SameFile(info, after) {
		return
	}
	identity, ok := c.contentReuseIdentity(path, after)
	if !ok || identity != before {
		return
	}
	c.repairHint.file.CompareAndSwap(nil, &reuseRepair{path: path, fingerprint: Fingerprint{
		Digest: digest, Mode: after.Mode(), Modified: after.ModTime(), Size: after.Size(), ReuseIdentity: identity,
	}})
}

// A changed directory generation can seed another attempt only when its
// bound directory identity and complete child membership are unchanged.
func (c *reuseParentCache) noteDirectoryRepair(ctx context.Context, directory *os.Root, info fs.FileInfo,
	entries map[string]Fingerprint, index int, generation [reuseIdentitySize]byte,
) {
	if c.repairHint == nil || !c.repairHint.allowDirectory || c.repairHint.directory.Load() != nil || len(c.options.Roots) != 1 {
		return
	}
	path := c.manifest.nodes[index].path
	if !Within(c.options.Roots[0], path) || !validateReuseDirectory(ctx, directory, info, c.manifest, entries, index) {
		return
	}
	end, err := directory.Stat(".")
	if err != nil || end.Mode() != info.Mode() || !os.SameFile(info, end) {
		return
	}
	after, ok := c.contentReuseIdentity(path, end)
	if !ok || generation != after {
		return
	}
	fingerprint := entries[path]
	fingerprint.ReuseIdentity = after
	c.repairHint.directory.CompareAndSwap(nil, &reuseRepair{path: path, fingerprint: fingerprint})
}

// reuseOneChangedSource can seed one changed file and its existing parent.
// A complete compact proof still has to accept the resulting candidate.
func reuseOneChangedSource(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	if previous.Bytes > options.MaxBytes || len(previous.Entries) > options.MaxFiles {
		return Snapshot{}, false, nil
	}
	hint := reuseRepairHints{allowDirectory: true}
	same, reused, err := reuseSnapshotWithRepairHint(ctx, options, previous, &hint)
	if reused || err != nil {
		return same, reused, err
	}
	file := hint.file.Load()
	directory := hint.directory.Load()
	if file == nil && directory == nil {
		return Snapshot{}, false, nil
	}
	next := previous
	next.Entries = maps.Clone(previous.Entries)
	if directory != nil {
		next.Entries[directory.path] = directory.fingerprint
		if file == nil {
			var fileOnly reuseRepairHints
			verified, reused, err := reuseSnapshotWithRepairHint(ctx, options, next, &fileOnly)
			if reused || err != nil {
				return verified, reused, err
			}
			file = fileOnly.file.Load()
		}
		if file == nil || filepath.Dir(file.path) != directory.path {
			return Snapshot{}, false, nil
		}
	}

	providers, ok := reuseGoProviders(ctx, options)
	if !ok || reuseRevision(providers, previous.reuseTree, previous.Entries) != previous.Revision {
		return Snapshot{}, false, nil
	}
	old := previous.Entries[file.path]
	baseBytes := previous.Bytes - old.Size
	if baseBytes < 0 || file.fingerprint.Size > options.MaxBytes-baseBytes {
		return Snapshot{}, false, nil
	}
	next.Entries[file.path] = file.fingerprint
	next.Bytes = baseBytes + file.fingerprint.Size
	updated := *previous.reuseTree
	if group, ok := updated.bulkShallow[filepath.Dir(file.path)]; ok &&
		updated.shallow[group].bulkID != ([sha256.Size]byte{}) {
		updated.shallow = slices.Clone(updated.shallow)
		root := &updated.shallow[group]
		root.bulkID, _ = shallowSelectionID(nil, *root, updated.nodes, next.Entries)
	}
	updated.reusedBytes += file.fingerprint.Size - old.Size
	next.reuseTree = &updated
	next.Revision = reuseRevision(providers, next.reuseTree, next.Entries)
	verified, reused, err := reuseUnchangedSnapshot(ctx, options, next)
	if !reused || err != nil {
		return Snapshot{}, false, err
	}
	verified.HashedBytes += file.fingerprint.Size
	verified.ReusedBytes -= file.fingerprint.Size
	return verified, true, nil
}
