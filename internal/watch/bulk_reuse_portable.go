//go:build !linux && !darwin

package watch

import (
	"context"
	"io/fs"
	"os"
	"time"
)

type bulkDirectoryProof struct{}

func (*bulkDirectoryProof) openVerifiedDeepChild(context.Context, *os.Root, string, fs.FileMode, *reuseManifest, map[string]Fingerprint, int, time.Time) (*os.File, fs.FileInfo) {
	return nil, nil
}
