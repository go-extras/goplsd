package watch

import (
	"context"
	"errors"
	"os"
)

// maxSimultaneousLeases bounds the read leases, and so the descriptors, that
// one revalidation batch holds at a time.
const maxSimultaneousLeases = 64

// revalidateSnapshotOpenBatches proves that every file that another process
// opened since the last check still holds its recorded content. Each batch
// verifies at most maxSimultaneousLeases files under read leases and drains
// the open events while the leases are held. A file whose open the drain
// reports is verified again in a later batch, also if this batch or an earlier
// one has just verified it. The drain leaves out the opens of this process.
// Beyond one verification of each file opened since the last check, the
// files verified again are bounded by the number of proofs; past that, the
// caller falls back to a complete scan. Any change event, missing proof, failed
// verification or lost lease still makes the snapshot not current.
func revalidateSnapshotOpenBatches[K comparable, P any](ctx context.Context, opens map[K]int, proofs map[K]P,
	verify func(context.Context, P) (*os.File, error), leaseCurrent func(*os.File) bool,
	drain func() (map[K]int, bool, error)) (bool, error) {
	budget := max(len(opens)+len(proofs), maxSimultaneousLeases)
	pending := make([]K, 0, len(opens))
	queued := make(map[K]bool, len(opens))
	for key := range opens {
		pending = append(pending, key)
		queued[key] = true
	}
	for len(pending) > 0 {
		size := min(len(pending), maxSimultaneousLeases)
		if size > budget {
			return false, nil
		}
		budget -= size
		batch := pending[:size]
		pending = pending[size:]
		for _, key := range batch {
			delete(queued, key)
		}
		current, opened, err := revalidateSnapshotBatch(ctx, batch, proofs, verify, leaseCurrent, drain)
		if err != nil || !current {
			return false, err
		}
		for key := range opened {
			if !queued[key] {
				queued[key] = true
				pending = append(pending, key)
			}
		}
	}
	return true, nil
}

// revalidateSnapshotBatch verifies one batch and returns the opens that its
// drain reported.
func revalidateSnapshotBatch[K comparable, P any](ctx context.Context, batch []K, proofs map[K]P,
	verify func(context.Context, P) (*os.File, error), leaseCurrent func(*os.File) bool,
	drain func() (map[K]int, bool, error)) (current bool, opened map[K]int, resultErr error) {
	leases := make([]*os.File, 0, len(batch))
	defer func() {
		for _, file := range leases {
			if err := file.Close(); err != nil {
				current = false
				resultErr = errors.Join(resultErr, err)
			}
		}
		if !current {
			opened = nil
		}
	}()
	for _, key := range batch {
		proof, ok := proofs[key]
		if !ok {
			return false, nil, nil
		}
		file, err := verify(ctx, proof)
		if err != nil || file == nil {
			return false, nil, err
		}
		leases = append(leases, file)
	}
	// Drain while the verified descriptors still hold their read leases. A
	// writer that opens one of the files breaks its lease, or reports a change.
	// This batch then proves the file only up to that open.
	opened, changed, err := drain()
	if err != nil {
		return false, nil, err
	}
	if changed {
		return false, nil, nil
	}
	for _, file := range leases {
		if !leaseCurrent(file) {
			return false, nil, nil
		}
	}
	return true, opened, nil
}
