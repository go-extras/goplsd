//go:build !darwin

package watch

import (
	"context"
	"io/fs"
	"os"
	"time"
)

type bulkDirectoryProof struct{}

type checkoutDirectoryCursors struct{}

func newCheckoutDirectoryCursors() *checkoutDirectoryCursors { return nil }
func (*checkoutDirectoryCursors) clear()                     {}

func (*bulkDirectoryProof) setDirectoryCursors(*checkoutDirectoryCursors) {}

const supportsShallowBulk = false

func (*bulkDirectoryProof) enableSubtreeWorkers()           {}
func (*bulkDirectoryProof) startWorkers(int, *checkoutEdit) {}

func (*scanner) walkBulkRoot(*os.Root, fs.FileInfo, string, string, []fs.FileInfo, bool) (bool, error) {
	return false, nil
}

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

func (*reuseParentCache) matchSiblings(context.Context, map[string]Fingerprint, []int) (int, bool) {
	return 0, false
}
