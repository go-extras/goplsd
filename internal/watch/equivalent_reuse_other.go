//go:build !darwin

package watch

import (
	"context"

	"github.com/go-extras/goplsd/internal/gitindex"
)

func equivalentNativeSupported() bool { return false }

func scanEquivalentNative(context.Context, Options, Snapshot, string, string, *gitindex.Index) (Snapshot, bool, error) {
	return Snapshot{}, false, nil
}
