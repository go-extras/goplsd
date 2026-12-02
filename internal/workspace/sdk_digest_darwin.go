package workspace

import (
	"context"
	"encoding/hex"

	"github.com/go-extras/goplsd/internal/watch"
)

type sdkProof = watch.FileDigestProof

func captureSDKDigest(ctx context.Context, path string) (string, sdkProof, error) {
	digest, proof, err := watch.ProveFileDigest(ctx, path, sdkExecutableLimit)
	return hex.EncodeToString(digest[:]), proof, err
}
