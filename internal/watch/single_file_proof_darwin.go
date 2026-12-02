package watch

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"os"
	"path/filepath"

	"github.com/go-extras/goplsd/internal/safefs"
)

// FileDigestProof binds a checked digest to a Darwin file data generation.
// A zero value always requires reading the file.
type FileDigestProof struct {
	identity [reuseIdentitySize]byte
}

// ProveFileDigest hashes the opened regular file. It retains a proof only if
// two observations bracket the hash of that same inode.
func ProveFileDigest(ctx context.Context, path string, limit int64) (digest [sha256.Size]byte, proof FileDigestProof, err error) {
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return digest, proof, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	name := filepath.Base(path)
	before, err := root.Lstat(name)
	if err != nil {
		return digest, proof, err
	}
	if !before.Mode().IsRegular() {
		return digest, proof, safefs.ErrNotRegular
	}
	first, ok := contentReuseIdentity(path, before)
	digest, after, err := safefs.HashObservedFile(ctx, root, name, before, limit, nil)
	if err != nil || !ok || !os.SameFile(before, after) {
		return digest, proof, err
	}
	last, ok := contentReuseIdentity(path, after)
	if ok && last == first {
		proof.identity = last
	}
	return digest, proof, nil
}

// Matches verifies read access and the same data generation at the current path.
func (p FileDigestProof) Matches(ctx context.Context, path string, limit int64) (matched bool) {
	if ctx.Err() != nil || limit < 0 || limit == math.MaxInt64 || p == (FileDigestProof{}) {
		return false
	}
	root, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer func() {
		if root.Close() != nil {
			matched = false
		}
	}()
	f, info, err := safefs.OpenRegular(root, filepath.Base(path))
	if err != nil {
		return false
	}
	defer func() {
		if f.Close() != nil {
			matched = false
		}
	}()
	if info.Size() < 0 || info.Size() > limit || !info.Mode().IsRegular() {
		return false
	}
	id, ok := contentReuseIdentity(path, info)
	return ok && id == p.identity && ctx.Err() == nil
}
