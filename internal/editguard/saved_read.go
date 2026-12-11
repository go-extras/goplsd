package editguard

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// ResolveSavedReadURI also requires that the admitted inventory contains the
// location. This excludes filtered files and unobserved dependency paths.
func ResolveSavedReadURI(policy Policy, uri string) (string, error) {
	resolved, _, err := savedReadTarget(policy, uri)
	return resolved, err
}

func savedReadTarget(policy Policy, uri string) (string, watch.Fingerprint, error) {
	v, err := newValidator(policy)
	if err != nil {
		return "", watch.Fingerprint{}, err
	}
	path, err := watch.URIPath(uri)
	if err != nil {
		return "", watch.Fingerprint{}, err
	}
	resolved, err := v.target(path, false)
	if err != nil {
		return "", watch.Fingerprint{}, err
	}
	expected, exists := v.observedFile(path, resolved)
	if !exists || !expected.Mode.IsRegular() {
		return "", watch.Fingerprint{}, v.failure(contract.CodePermissionDenied, nil)
	}
	return resolved, expected, nil
}

// ReadSavedURI reads bytes from an already observed read root. The caller must
// still validate its snapshot after completing the semantic request.
func ReadSavedURI(ctx context.Context, policy Policy, uri string) (string, []byte, error) {
	resolved, expected, err := savedReadTarget(policy, uri)
	if err != nil {
		return "", nil, err
	}
	v := validator{policy: policy}
	if link, linked := v.linkedFile(resolved); linked {
		content, _, err := policy.Snapshot.ReadAliasedFile(ctx, link.key, int64(policy.MaxBytes))
		if errors.Is(err, safefs.ErrTooLarge) {
			return "", nil, v.failure(contract.CodeResourceExhausted, err)
		}
		if err != nil {
			return "", nil, v.failure(contract.CodeNotReady, err)
		}
		return resolved, content, nil
	}
	root, name, err := v.openRootWithin(resolved, policy.ReadRoots)
	if err != nil {
		return "", nil, err
	}
	content, info, readErr := safefs.ReadFile(ctx, root, name, int64(policy.MaxBytes))
	if err := errors.Join(readErr, root.Close()); err != nil {
		if errors.Is(err, safefs.ErrTooLarge) {
			return "", nil, v.failure(contract.CodeResourceExhausted, err)
		}
		return "", nil, v.failure(contract.CodeNotReady, err)
	}
	if !expected.MatchesSavedRead(info, content, time.Now()) {
		return "", nil, v.failure(contract.CodeNotReady, nil)
	}
	return resolved, content, nil
}

func (v *validator) observedFile(path, resolved string) (watch.Fingerprint, bool) {
	entries := v.policy.Snapshot.Entries
	if entry, ok := entries[filepath.Clean(path)]; ok {
		return entry, true
	}
	if entry, ok := entries[resolved]; ok {
		return entry, true
	}
	// Inventory keys may preserve logical roots when a URI already refers
	// to the same file through a physical root.
	for _, root := range v.policy.ReadRoots {
		physical, err := canonical(root)
		if err != nil || !watch.Within(physical, resolved) {
			continue
		}
		relative, err := filepath.Rel(physical, resolved)
		if err == nil {
			if entry, ok := entries[filepath.Join(root, relative)]; ok {
				return entry, true
			}
		}
	}
	return watch.Fingerprint{}, false
}
