//go:build !darwin

package watch

import (
	"context"
	"io/fs"
	"os"
)

func bulkLeafNode(reuseManifestNode) bool { return false }

func (*reuseParentCache) validateBulkLeaf(context.Context, *os.Root, fs.FileInfo, map[string]Fingerprint, int) bool {
	return false
}
