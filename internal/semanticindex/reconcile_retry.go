package semanticindex

import (
	"context"
	"errors"
	"slices"

	"github.com/go-extras/goplsd/internal/contract"
)

const reconcileRetryBytes = 8 << 20

// reconcileRetry holds one rejected successor's checked package artifacts.
// The next build must compute each key again and pass all publication fences.
// These payloads are invisible to readers and never reach the persistent
// store unless a build using them publishes successfully.
type reconcileRetry struct {
	checkout   string
	generation uint64
	payloads   map[string][]byte
}

func retainReconcileRetry(ctx context.Context, request publishRequest, err error, checked []*artifact) *reconcileRetry {
	typed, ok := errors.AsType[*contract.Error](err)
	changed := errors.Is(err, ErrInputsChanged) || ok && typed.Data().Code == contract.CodeNotReady
	if !changed || ctx.Err() != nil || len(checked) == 0 {
		return nil
	}
	retry := &reconcileRetry{checkout: request.Checkout, generation: request.Generation}
	remaining := reconcileRetryBytes
	for _, pkg := range checked {
		if ctx.Err() != nil {
			return nil
		}
		data, err := encodeArtifact(pkg)
		if err != nil || len(data) > remaining {
			continue
		}
		if retry.payloads == nil {
			retry.payloads = make(map[string][]byte)
		}
		retry.payloads[pkg.key] = slices.Clone(data)
		remaining -= len(data)
		if remaining == 0 {
			break
		}
	}
	if len(retry.payloads) == 0 {
		return nil
	}
	return retry
}
