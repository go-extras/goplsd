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

func (*bulkDirectoryProof) matchesDeep(context.Context, *os.Root, *reuseManifest, map[string]Fingerprint, int, time.Time) bool {
	return false
}

func (*bulkDirectoryProof) canMatchDeep(*reuseManifest, int) bool { return false }

func (*bulkDirectoryProof) sameDeepDirectory(int, fs.FileInfo) bool { return false }
