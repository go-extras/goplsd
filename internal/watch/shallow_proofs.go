package watch

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"path/filepath"
	"sync"
)

const maxSharedShallowProofs = 2048

// SharedShallowProofs shares completed native file checks between overlapping
// observations. A semantic engine owns one instance for its external inputs.
// The zero value is ready to use.
type SharedShallowProofs struct {
	mu     sync.Mutex
	joined uint64
	active int
	ready  map[shallowProofKey]uint64
}

type shallowProofKey struct {
	selection [sha256.Size]byte
	directory shallowDirectoryState
}

type shallowProofScan struct {
	pool   *SharedShallowProofs
	ticket uint64
	roots  []reuseShallowRoot
}

func (pool *SharedShallowProofs) start(roots []reuseShallowRoot) shallowProofScan {
	if pool == nil {
		return shallowProofScan{}
	}
	pool.mu.Lock()
	pool.joined++
	pool.active++
	ticket := pool.joined
	pool.mu.Unlock()
	return shallowProofScan{pool: pool, ticket: ticket, roots: roots}
}

func (scan shallowProofScan) finish() {
	if scan.pool == nil {
		return
	}
	pool := scan.pool
	pool.mu.Lock()
	pool.active--
	if pool.active == 0 {
		pool.ready = nil
		pool.joined = 0
	}
	pool.mu.Unlock()
}

func (scan shallowProofScan) check(ctx context.Context, group int, verify func() bool) bool {
	if scan.pool == nil {
		return verify()
	}
	root := scan.roots[group]
	if root.bulkID == ([sha256.Size]byte{}) || root.membership == (shallowDirectoryState{}) {
		return verify()
	}

	pool := scan.pool
	key := shallowProofKey{root.bulkID, root.membership}
	pool.mu.Lock()
	if pool.ready[key] >= scan.ticket {
		pool.mu.Unlock()
		return ctx.Err() == nil
	}
	// A later scan must not use this proof. Take the cutoff before any of
	// the native check runs, including its initial directory stat.
	before := pool.joined
	overlap := pool.active > 1
	pool.mu.Unlock()

	if !verify() {
		return false
	}
	if overlap && ctx.Err() == nil {
		pool.mu.Lock()
		producer, exists := pool.ready[key]
		if before > producer && (exists || len(pool.ready) < maxSharedShallowProofs) {
			if pool.ready == nil {
				pool.ready = make(map[shallowProofKey]uint64)
			}
			pool.ready[key] = before
		}
		pool.mu.Unlock()
	}
	return true
}

// shallowSelectionID covers the native proof predicate, including full size
// and modification time even for files carrying only a Go-header digest.
func shallowSelectionID(buffer []byte, root reuseShallowRoot, nodes []reuseManifestNode, entries map[string]Fingerprint) ([sha256.Size]byte, []byte) {
	buffer = append(append(buffer[:0], root.path...), 0)
	for _, index := range root.bulkFiles {
		path := nodes[index].path
		entry := entries[path]
		buffer = append(append(buffer, filepath.Base(path)...), 0)
		buffer = binary.LittleEndian.AppendUint64(buffer, uint64(entry.Mode))
		// #nosec G115 -- Preserve the signed size bit pattern in the proof key.
		buffer = binary.LittleEndian.AppendUint64(buffer, uint64(entry.Size))
		// #nosec G115 -- Preserve the signed timestamp bit pattern in the proof key.
		buffer = binary.LittleEndian.AppendUint64(buffer, uint64(entry.Modified.Unix()))
		// #nosec G115 -- Nanosecond returns a value in [0, 999999999].
		buffer = binary.LittleEndian.AppendUint32(buffer, uint32(entry.Modified.Nanosecond()))
		buffer = append(buffer, entry.ReuseIdentity[:]...)
	}
	return sha256.Sum256(buffer), buffer
}
