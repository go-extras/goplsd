//go:build !darwin

package watch

import (
	"context"
	"io/fs"
	"os"
	"time"
)

type bulkDirectoryProof struct{}

const supportsShallowBulk = false

func (*bulkDirectoryProof) matchesShallow(context.Context, *os.Root, *reuseManifest, map[string]Fingerprint, []int) bool {
	return false
}

func (*bulkDirectoryProof) matchesDeepTree(context.Context, *os.Root, fs.FileInfo, *reuseManifest, map[string]Fingerprint, int, time.Time) bool {
	return false
}

func (*bulkDirectoryProof) openVerifiedDeepChild(context.Context, *os.Root, string, fs.FileMode, *reuseManifest, map[string]Fingerprint, int, time.Time) (*os.File, fs.FileInfo) {
	return nil, nil
}

func (*bulkDirectoryProof) canMatchDeep(*reuseManifest, int) bool { return false }
