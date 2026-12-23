package watch

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

// Limit the speculative read. Large edits use the ordinary scanner.
const maxCheckoutEditBytes = 1 << 20

// A partition can nominate one saved source while it still holds the
// checked parent. Only the winner writes the candidate, and the caller
// reads it after joining every partition. The failed walk proves nothing.
type checkoutEdit struct {
	missed  atomic.Int32 // First mismatched leaf in a root walk. Zero is reserved for the root.
	claimed atomic.Bool
	bytes   int64
	path    string
	file    Fingerprint
}

func (e *checkoutEdit) observe(ctx context.Context, options Options, parent *os.Root, name, path string, info fs.FileInfo, previous Fingerprint) {
	if filepath.Ext(path) != ".go" || !info.Mode().IsRegular() || previous.HeaderBytes != 0 ||
		info.Size() > maxCheckoutEditBytes || previous.Size < 0 || previous.Size > e.bytes ||
		!e.claimed.CompareAndSwap(false, true) {
		return
	}
	// Use the ordinary generation-fenced read with the rest of the
	// checkout already charged against the byte limit.
	options.MaxBytes = min(maxCheckoutEditBytes, options.MaxBytes-(e.bytes-previous.Size))
	s := scanner{ctx: ctx, options: options, reusePath: newContentReuseDomains(),
		result: Snapshot{Entries: make(map[string]Fingerprint)}}
	if s.walkFile(parent, name, path, path, info, false) != nil {
		return
	}
	e.path, e.file = path, s.result.Entries[path]
}

func (e *checkoutEdit) verify(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	old := previous.Entries[e.path]
	if old == e.file || e.file.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		return Snapshot{}, false, nil
	}
	tree := *previous.reuseTree
	if e.file.Modified.After(tree.newestFile) {
		tree.newestFile = e.file.Modified
	}
	next := previous
	next.Entries = maps.Clone(previous.Entries)
	next.Entries[e.path] = e.file
	next.Bytes = previous.Bytes - old.Size + e.file.Size
	if next.editReachesNotListed(ctx, options, e.path) {
		return Snapshot{}, false, nil
	}
	// A new revision also commits to the original directory identities.
	// Require them on both the bulk and scalar paths. Recheck every name,
	// including the saved file, without accepting a second edit.
	tree.subtrees = true
	next.reuseTree = &tree
	next.Revision = reuseRevision(nil, &tree, next.Entries)
	got, ok, err := reuseUnchangedSnapshot(ctx, options, next)
	if !ok || err != nil {
		return Snapshot{}, false, err
	}
	// The second walk proved the exact topology. Only byte totals on
	// the path to the root and the file's accounting can have changed.
	if delta := e.file.Size - old.Size; delta != 0 {
		tree.nodes = slices.Clone(tree.nodes)
		for path := e.path; ; path = filepath.Dir(path) {
			i, found := slices.BinarySearchFunc(tree.nodes, path, func(n reuseManifestNode, p string) int {
				return strings.Compare(n.path, p)
			})
			if !found {
				return Snapshot{}, false, nil
			}
			tree.nodes[i].subtreeBytes += delta
			if i == tree.roots[0] {
				break
			}
		}
	}
	if old.ReuseIdentity == ([reuseIdentitySize]byte{}) {
		tree.hashedBytes -= old.Size
	} else {
		tree.reusedBytes -= old.Size
	}
	got.HashedBytes, got.ReusedBytes = tree.hashedBytes+e.file.Size, tree.reusedBytes
	tree.reusedBytes += e.file.Size
	tree.subtrees = false
	return got, true, nil
}
