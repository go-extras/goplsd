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
