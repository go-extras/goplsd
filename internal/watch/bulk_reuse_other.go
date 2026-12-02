//go:build !darwin

package watch

import (
	"context"
	"os"
)

type bulkDirectoryProof struct{}

const supportsShallowBulk = false

func bulkShallowFileCount(int) bool { return false }

func (*bulkDirectoryProof) matchesShallow(context.Context, *os.Root, *reuseManifest, map[string]Fingerprint, []int) bool {
	return false
}
