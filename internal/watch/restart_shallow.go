package watch

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/go-extras/goplsd/internal/contract"
)

// ScanWithRestartShallowDigests uses saved content only while the live
// shallow mount scope matches the supplied same-boot observation. It scans
// every live name, and a file without an exact generation proof is read.
func ScanWithRestartShallowDigests(ctx context.Context, options Options, seed map[string]Fingerprint, scope [sha256.Size]byte) (Snapshot, error) {
	if len(seed) == 0 || scope == ([sha256.Size]byte{}) || options.RestartShallowScope() != scope {
		return Scan(ctx, options)
	}
	options.restartShallowSeed = seed
	// The separate seed never reaches the generic size/mtime reuse path.
	snapshot, err := Scan(ctx, options)
	if err != nil || options.RestartShallowScope() == scope {
		return snapshot, err
	}
	options.restartShallowSeed = nil
	return Scan(ctx, options)
}

func (s *scanner) proveRestartShallowFile(parent *os.Root, name, logical, physical string, info fs.FileInfo) (Fingerprint, bool) {
	previous, ok := s.options.restartShallowSeed[logical]
	if !ok || logical != physical || s.options.bindings[filepath.Dir(logical)].incarnation == "" ||
		previous.ReuseIdentity == ([reuseIdentitySize]byte{}) || !previous.Mode.IsRegular() ||
		previous.Mode != info.Mode() || previous.Size != info.Size() || !previous.Modified.Equal(info.ModTime()) || info.ModTime().After(s.cutoff) ||
		previous.HeaderBytes < 0 || previous.HeaderBytes > goHeaderProbeSize ||
		previous.HeaderBytes > 0 && int64(previous.HeaderBytes) >= previous.Size {
		return Fingerprint{}, false
	}
	limit := s.options.goHeaderLimit(logical)
	if limit >= 0 && limit != previous.HeaderBytes {
		return Fingerprint{}, false
	}
	before, ok := s.contentReuseIdentity(physical, info)
	if !ok || before != previous.ReuseIdentity || !restartShallowReadAccess(physical) {
		return Fingerprint{}, false
	}
	after, err := parent.Lstat(name)
	if err != nil || after.Mode() != info.Mode() || after.Size() != info.Size() ||
		!after.ModTime().Equal(info.ModTime()) || !os.SameFile(info, after) {
		return Fingerprint{}, false
	}
	verified, ok := s.contentReuseIdentity(physical, after)
	return previous, ok && verified == before
}

func (s *scanner) addReusedFile(logical string, previous Fingerprint) error {
	if previous.Size < 0 || previous.Size > s.options.MaxBytes-s.result.Bytes {
		return failure(contract.CodeResourceExhausted, nil)
	}
	if err := s.add(logical, previous); err != nil {
		return err
	}
	s.result.Bytes += previous.Size
	reused := previous.Size
	if previous.HeaderBytes > 0 {
		reused = int64(previous.HeaderBytes)
	}
	s.result.ReusedBytes += reused
	return nil
}
