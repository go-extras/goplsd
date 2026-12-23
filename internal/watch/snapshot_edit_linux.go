//go:build linux

package watch

import (
	"context"
	"crypto/sha256"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// A checkout edit needs independent agreement from the directory watch
// (one name) and the file marks (one inode). Neither stream alone can
// distinguish all the cases that need a new walk.
type journalWrite struct {
	watch   int32
	name    string
	options Options
	before  Snapshot
	after   Snapshot
}

func (edit *journalWrite) accept(watch int32, mask uint32, name string) bool {
	if name == "" || mask == 0 || mask&^uint32(unix.IN_MODIFY|unix.IN_CLOSE_WRITE) != 0 {
		return false
	}
	if edit.name == "" {
		edit.watch, edit.name = watch, name
	}
	return edit.watch == watch && edit.name == name
}

// Only the private, serialized observation may advance a settled journal.
// SnapshotJournal.Current and the checks during construction still reject
// every change. Aliases, header-only inputs and provider discovery can
// affect more than one entry or contribute to the revision outside Entries.
func (j *platformSnapshotJournal) observe(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var edit journalWrite
	var target *journalWrite
	if j.settled && j.files != nil && !j.files.multiplePaths && !previous.HasAliases &&
		len(options.ShallowRoots) == 0 && len(options.GoCandidates) == 0 {
		edit.options, edit.before = options, previous
		target = &edit
	}
	current, err := j.currentLocked(ctx, true, target)
	return edit.after, current, err
}

// Take only the one write. Leave all opens for ordinary revalidation.
// Any later event is recorded independently. From here on a failed check
// discards the journal, including any provisional change to its proofs.
func (j *fanotifyFileJournal) takeWrite(ctx context.Context) (fanotifyFileKey, snapshotFileProof, bool) {
	j.group.mu.Lock()
	defer j.group.mu.Unlock()
	if j.pumpLocked(ctx) != nil || !j.changed || j.written.handle == "" {
		return fanotifyFileKey{}, snapshotFileProof{}, false
	}
	key := j.written
	proof, found := j.proofs[key]
	j.changed, j.written = false, fanotifyFileKey{}
	return key, proof, found
}

func singleName(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

func (j *platformSnapshotJournal) refreshFile(ctx context.Context, edit *journalWrite) bool {
	key, proof, found := j.files.takeWrite(ctx)
	if !found || filepath.Base(proof.path) != edit.name || !singleName(proof.info) {
		return false
	}
	watch, found := j.watched[filepath.Dir(proof.path)]
	if !found || watch != edit.watch {
		return false
	}
	old, found := edit.before.Entries[proof.path]
	if !found || old != proof.fingerprint || old.HeaderBytes != 0 || !old.Mode.IsRegular() || old.NotRead() {
		return false
	}
	unchanged := edit.before.Bytes - old.Size
	next, data, ok := j.readWriteProof(ctx, key, proof, edit.options.MaxBytes-unchanged)
	if !ok || edit.before.embedsBelow(proof.path) && edit.before.changesListing(edit.options, proof.path, data) {
		return false
	}
	// Release the lease before copying and sorting the inventory. Both
	// event streams are checked again before the observation is published.
	s := scanner{ctx: ctx, options: edit.options, result: edit.before, reusePath: newContentReuseDomains()}
	next.fingerprint.ReuseIdentity, _ = s.contentReuseIdentity(proof.path, next.info)
	s.result.Entries = maps.Clone(edit.before.Entries)
	s.result.Entries[proof.path] = next.fingerprint
	s.result.ReusedBytes = unchanged
	s.result.HashedBytes = next.fingerprint.Size
	s.result.Bytes = unchanged + next.fingerprint.Size
	after, err := s.finishInventory(nil)
	if err != nil || ctx.Err() != nil {
		return false
	}
	edit.after = after
	// A peer may consult our proof while it settles its own verification
	// opens. Publish the entire new proof under the same lock.
	j.files.group.mu.Lock()
	j.files.proofs[key] = next
	j.files.group.mu.Unlock()
	return true
}

func (j *platformSnapshotJournal) readWriteProof(ctx context.Context, key fanotifyFileKey, proof snapshotFileProof, budget int64) (result snapshotFileProof, data []byte, ok bool) {
	file, err := openSnapshotFile(proof)
	if err != nil {
		return snapshotFileProof{}, nil, false
	}
	defer func() {
		if file.Close() != nil {
			ok = false
		}
	}()
	info, err := file.Stat()
	if err != nil || !os.SameFile(proof.info, info) || !leaseSnapshotFile(file) {
		return snapshotFileProof{}, nil, false
	}
	info, err = file.Stat()
	if err != nil || !singleName(info) || info.Mode() != proof.fingerprint.Mode || info.Size() < 0 || info.Size() > maxCheckoutEditBytes ||
		info.Size() > budget {
		return snapshotFileProof{}, nil, false
	}
	if current, known := j.files.fileKey(file, info); !known || current != key {
		return snapshotFileProof{}, nil, false
	}
	data = make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil || ctx.Err() != nil {
		return snapshotFileProof{}, nil, false
	}
	after, err := os.Lstat(proof.path)
	if err != nil || !singleName(after) || !sameSnapshotFile(info, after) || !snapshotReadLeaseCurrent(file) {
		return snapshotFileProof{}, nil, false
	}
	proof.info = info
	proof.fingerprint = Fingerprint{Digest: sha256.Sum256(data), Size: info.Size(), Mode: info.Mode(), Modified: info.ModTime()}
	return proof, data, true
}
