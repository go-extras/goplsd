package manager

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/watch"
)

// SavedNavigation is a single definition or references call on a disk keeper.
type SavedNavigation struct {
	URI                string
	ByteOffset         int
	References         bool
	IncludeDeclaration bool
	// RequireNoTests preserves a non-test indexed profile when a native
	// workspace could include Go test variants in its result.
	RequireNoTests bool
}

type savedNavigator interface {
	Navigate(context.Context, keeper.Navigation) ([]keeper.Location, error)
}

// NavigateSaved admits a read under the native keeper lane without opening a
// downstream MCP client. The returned metadata still requires a delivery pin.
func (l *Lease) NavigateSaved(parent context.Context, query SavedNavigation, minSequence uint64) ([]keeper.Location, Metadata, error) {
	if l.entry.spec.Indexed || query.ByteOffset < 0 {
		return nil, Metadata{}, requestError(parent, contract.Identity{}, contract.CodeInvalidConfiguration, nil)
	}
	ctx, _, meta, _, finish, err := l.beginOperation(parent, int64(len(query.URI)), minSequence, false, false, "", false)
	if err != nil {
		return nil, Metadata{}, err
	}
	defer finish()
	policy, session, err := l.navigationPolicy(ctx, meta)
	if err != nil {
		return nil, meta, err
	}
	navigator, ok := session.(savedNavigator)
	if !ok {
		return nil, meta, requestError(ctx, meta.Identity, contract.CodeUnsupportedBackend, nil)
	}
	path, position, err := readNavigationPosition(ctx, policy, query)
	if err != nil {
		return nil, meta, navigationError(ctx, meta.Identity, err)
	}
	if query.RequireNoTests {
		for path := range policy.Snapshot.Entries {
			if err := ctx.Err(); err != nil {
				return nil, meta, navigationError(ctx, meta.Identity, err)
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil, meta, requestError(ctx, meta.Identity, contract.CodeIndexQuery, nil)
			}
		}
	}
	locations, err := navigator.Navigate(ctx, keeper.Navigation{URI: keeper.FileURI(path), Position: position,
		References: query.References, IncludeDeclaration: query.IncludeDeclaration})
	if err != nil {
		return nil, meta, navigationError(ctx, meta.Identity, err)
	}
	if err := validateNavigationLocations(ctx, policy, locations); err != nil {
		return nil, meta, navigationError(ctx, meta.Identity, err)
	}
	if err := l.accept(ctx, meta, locations); err != nil {
		return nil, meta, err
	}
	return locations, meta, nil
}

// ValidateSavedPosition checks the byte offset and scope against an indexed
// result's already-fenced inventory before publishing or selecting fallback.
// A test origin cannot fall back from a test-excluded view.
func (l *Lease) ValidateSavedPosition(ctx context.Context, meta Metadata, query SavedNavigation) error {
	policy, session, err := l.navigationPolicy(ctx, meta)
	if err != nil {
		return err
	}
	path, _, err := readNavigationPosition(ctx, policy, query)
	if err != nil {
		return navigationError(ctx, meta.Identity, err)
	}
	m := l.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.entry.session != session {
		return requestError(ctx, meta.Identity, contract.CodeStaleGeneration, nil)
	}
	if err := l.checkObservationLocked(ctx, session, meta, nil); err != nil {
		return err
	}
	// A test origin is outside the profile. Refuse before borrowing a native
	// keeper that would load the tests this view deliberately excluded.
	if query.RequireNoTests && strings.HasSuffix(path, "_test.go") {
		return requestError(ctx, meta.Identity, contract.CodeIndexQuery, nil)
	}
	return nil
}

func (l *Lease) navigationPolicy(ctx context.Context, meta Metadata) (editguard.Policy, Session, error) {
	m, e := l.manager, l.entry
	m.mu.Lock()
	defer m.mu.Unlock()
	session := e.session
	if err := l.checkObservationLocked(ctx, session, meta, nil); err != nil {
		return editguard.Policy{}, nil, err
	}
	return editguard.Policy{Identity: meta.Identity, ProfileKey: e.spec.ProfileKey, OriginClient: l.clientID,
		DiskRevision: meta.Revision, ReadRoots: e.spec.ReadRoots, EditRoots: e.spec.EditRoots,
		ExcludedRoots: e.spec.ExcludedRoots, Snapshot: e.inventory, MaxBytes: m.options.MaxResultBytes, MaxFiles: m.options.MaxFiles}, session, nil
}

// Inventory returns the files that the result with this metadata was checked
// against. It fails if the context has moved on since.
func (l *Lease) Inventory(ctx context.Context, meta Metadata) (watch.Options, watch.Snapshot, error) {
	m, e := l.manager, l.entry
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := l.checkObservationLocked(ctx, e.session, meta, nil); err != nil {
		return watch.Options{}, watch.Snapshot{}, err
	}
	return e.watchOptions, e.inventory, nil
}

func readNavigationPosition(ctx context.Context, policy editguard.Policy, query SavedNavigation) (string, keeper.Position, error) {
	path, source, err := editguard.ReadSavedURI(ctx, policy, query.URI)
	if err != nil {
		return "", keeper.Position{}, err
	}
	if filepath.Ext(path) != ".go" {
		return "", keeper.Position{}, requestError(ctx, policy.Identity, contract.CodeInvalidConfiguration, nil)
	}
	position, err := keeper.UTF16Position(source, query.ByteOffset)
	if err != nil {
		return "", keeper.Position{}, requestError(ctx, policy.Identity, contract.CodeInvalidConfiguration, err)
	}
	return path, position, nil
}

func validateNavigationLocations(ctx context.Context, policy editguard.Policy, locations []keeper.Location) error {
	checked := make(map[string]string)
	for i, location := range locations {
		if err := ctx.Err(); err != nil {
			return err
		}
		uri, ok := checked[location.URI]
		if !ok {
			if len(checked) >= policy.MaxFiles {
				return contract.NewError(contract.CodeResourceExhausted, policy.Identity, nil)
			}
			path, err := editguard.ResolveSavedReadURI(policy, location.URI)
			if err != nil {
				return err
			}
			uri = watch.PathURI(path)
			checked[location.URI] = uri
		}
		locations[i].URI = uri
	}
	return nil
}

func navigationError(ctx context.Context, identity contract.Identity, cause error) error {
	code := contract.CodeBackendFailure
	if failure, ok := errors.AsType[*contract.Error](cause); ok {
		code = failure.Data().Code
	}
	return requestError(ctx, identity, code, cause)
}
