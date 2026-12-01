//go:build !darwin

package watch

import (
	"context"
	"io/fs"
	"os"
)

type bulkDirectoryProof struct{}

func bulkReuseLeaf(reuseManifestNode) bool { return false }

func (*bulkDirectoryProof) matches(context.Context, *os.Root, fs.FileInfo, *reuseManifest, map[string]Fingerprint, int) bool {
	return false
}

const supportsShallowBulk = false

func bulkShallowFileCount(int) bool { return false }

func (*bulkDirectoryProof) matchesShallow(context.Context, *os.Root, *reuseManifest, map[string]Fingerprint, []int) bool {
	return false
}

func (*reuseParentCache) validateBulkLeaf(context.Context, *os.Root, string, fs.FileInfo, map[string]Fingerprint, int) (bool, bool) {
	return false, false
}
