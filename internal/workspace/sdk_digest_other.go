//go:build !darwin

package workspace

import "context"

type sdkProof struct{}

func (sdkProof) Matches(context.Context, string, int64) bool { return false }

func captureSDKDigest(ctx context.Context, path string) (string, sdkProof, error) {
	digest, err := fileDigest(ctx, path, sdkExecutableLimit)
	return digest, sdkProof{}, err
}
