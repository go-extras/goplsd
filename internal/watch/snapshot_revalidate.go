package watch

import (
	"context"
	"errors"
	"os"
)

// maxSimultaneousLeases bounds the read leases, and so the descriptors, that
// one revalidation batch holds at a time.
const maxSimultaneousLeases = 64

// revalidateSnapshotOpenBatches proves that every file opened since the last
// check still holds its recorded content. Each batch verifies at most
// maxSimultaneousLeases files under read leases and drains its own open
// events while the leases are held, exactly as a single batch would. An open
// of another file reported during a batch is revalidated in a later batch, so
// a file released by one batch and then reopened is verified again. So is a
// file of the batch that another process opened while the batch verified it.
// Beyond one verification of each file opened since the last check, the
// files verified again are bounded by the number of proofs; past that, the
// caller falls back to a complete scan. Any change event, missing proof, failed
// verification, lost lease or missing open of a verified file still makes the
// snapshot not current.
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
		current, others, err := revalidateSnapshotBatch(ctx, batch, proofs, verify, leaseCurrent, drain)
		if err != nil || !current {
			return false, err
		}
		for key := range others {
			if !queued[key] {
				queued[key] = true
				pending = append(pending, key)
			}
		}
	}
	return true, nil
}

// revalidateSnapshotBatch verifies one batch and returns the opens of other
// files that its drain reported.
func revalidateSnapshotBatch[K comparable, P any](ctx context.Context, batch []K, proofs map[K]P,
	verify func(context.Context, P) (*os.File, error), leaseCurrent func(*os.File) bool,
	drain func() (map[K]int, bool, error)) (current bool, others map[K]int, resultErr error) {
	leases := make([]*os.File, 0, len(batch))
	defer func() {
		for _, file := range leases {
			if err := file.Close(); err != nil {
				current = false
				resultErr = errors.Join(resultErr, err)
			}
		}
		if !current {
			others = nil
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
	// Drain self-open events while the verified descriptors still hold their
	// read leases. A writer cannot open and coalesce with one of these events
	// unless it releases its writable descriptor before verification.
	opened, changed, err := drain()
	if err != nil {
		return false, nil, err
	}
	if changed {
		return false, nil, nil
	}
	for _, key := range batch {
		switch count := opened[key]; {
		case count < 1:
			return false, nil, nil
		case count == 1:
			delete(opened, key)
		default:
			// Another process opened the file too. A writer would have
			// broken the lease checked below, or reported a change, so this
			// batch proves the file only up to that open; verify it again.
			opened[key] = count - 1
		}
	}
	for _, file := range leases {
		if !leaseCurrent(file) {
			return false, nil, nil
		}
	}
	return true, opened, nil
}
