package watch

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

type observedFileAliases struct {
	options Options
	targets map[string]string
}

func (a *observedFileAliases) target(path string) string {
	if a == nil {
		return ""
	}
	return a.targets[path]
}

func (a *observedFileAliases) sameTargets(other *observedFileAliases) bool {
	if a == nil || other == nil {
		return a == other
	}
	return maps.Equal(a.targets, other.targets)
}

// FileLink returns the physical file that the inventory read for path through
// a symbolic link, or "" when path names its file directly.
func (s Snapshot) FileLink(path string) string { return s.fileAliases.target(path) }

// SameFileLinks reports whether both inventories read the same files through
// links. An entry holds only what its file contained, so replacing a link with
// an equal file changes nothing else.
func (s Snapshot) SameFileLinks(other Snapshot) bool {
	return s.fileAliases.sameTargets(other.fileAliases)
}

func (s *scanner) recordFileAlias(logical, physical string) {
	for _, scope := range s.scopes {
		if !Within(scope.logical, logical) {
			continue
		}
		relative, err := filepath.Rel(scope.logical, logical)
		if err == nil && filepath.Join(scope.physical, relative) == physical {
			// This is an ordinary path relative to its pinned scan scope.
			return
		}
	}
	if s.result.fileAliases == nil {
		s.result.fileAliases = &observedFileAliases{options: s.options, targets: make(map[string]string)}
	}
	s.result.fileAliases.targets[logical] = physical
}

// ReadAliasedFile reads a regular file selected through an alias in this
// inventory. The alias must still name the same physical endpoint inside the
// pinned read roots or, with Options.LinkRoot, be a regular file of the
// selected checkout. Files selected by a forced configuration scan do not
// grant additional read authority. An ordinary path returns found=false.
func (s Snapshot) ReadAliasedFile(ctx context.Context, path string, limit int64) (data []byte, found bool, resultErr error) {
	target := s.fileAliases.target(path)
	if target == "" {
		return nil, false, nil
	}
	for _, name := range []string{path, target} {
		if slices.ContainsFunc(pathComponents(name), func(component string) bool { return strings.EqualFold(component, ".git") }) {
			return nil, true, failure(contract.CodePermissionDenied, nil)
		}
	}
	entry := s.Entries[path]
	if !entry.Mode.IsRegular() || entry.HeaderBytes != 0 {
		return nil, true, safefs.ErrChanged
	}
	if limit >= 0 && entry.Size > limit {
		return nil, true, safefs.ErrTooLarge
	}
	options := s.fileAliases.options
	scan := scanner{ctx: ctx, options: options}
	defer func() {
		resultErr = errors.Join(resultErr, scan.closeLinkRoot(resultErr == nil))
		for _, scope := range scan.scopes {
			if resultErr == nil {
				binding := options.bindings[scope.logical]
				checked, err := checkPinnedPath(scope.logical, binding)
				resultErr = err
				if err == nil && !checked {
					info, err := rootInfo(binding.physical)
					if err != nil || !os.SameFile(info, binding.info) {
						resultErr = failure(contract.CodeUnavailableRoot, err)
					}
				}
			}
			resultErr = errors.Join(resultErr, scope.base.root.Close())
		}
		if resultErr != nil {
			data = nil
		}
	}()
	for _, root := range options.Roots {
		root = filepath.Clean(root)
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		binding := options.bindings[root]
		if _, err := checkPinnedPath(root, binding); err != nil {
			return nil, true, err
		}
		base, err := openScanRoot(root, binding)
		if err != nil {
			return nil, true, err
		}
		scan.scopes = append(scan.scopes, scanScope{logical: root, physical: base.physical, base: base})
	}
	// Only a link below a read root may use the checkout's link authority.
	if !slices.ContainsFunc(scan.scopes, func(scope scanScope) bool {
		return Within(scope.logical, path) || Within(scope.physical, path)
	}) {
		return nil, true, failure(contract.CodePermissionDenied, nil)
	}
	resolver := pathResolver{scanner: &scan}
	defer func() { resultErr = errors.Join(resultErr, resolver.finish(resultErr == nil)) }()
	cursor, pending, err := resolver.anchor(path, nil)
	if err != nil {
		return nil, true, err
	}
	resolved, err := resolver.resolve(cursor, pending, false)
	if err != nil {
		return nil, true, err
	}
	if resolved.physical != target {
		return nil, true, safefs.ErrChanged
	}
	data, info, err := safefs.ReadFile(ctx, resolved.parent, resolved.name, entry.Size)
	if errors.Is(err, safefs.ErrTooLarge) {
		return nil, true, safefs.ErrChanged
	}
	if err != nil {
		return nil, true, err
	}
	if info.Mode() != entry.Mode || info.Size() != entry.Size || !info.ModTime().Equal(entry.Modified) || sha256.Sum256(data) != entry.Digest {
		return nil, true, safefs.ErrChanged
	}
	return data, true, nil
}

// LinkOptions returns the pinned options under which this inventory resolved
// files behind symbolic links. They are empty when it holds no such file.
func (s Snapshot) LinkOptions() Options {
	if s.fileAliases == nil {
		return Options{}
	}
	return s.fileAliases.options
}

// ReadLinkedInput reads a file that a pinned scan of options found behind a
// symbolic link in a deep or shallow root. It repeats the resolution under the
// link authority of the same options. The caller must compare the bytes with
// the digest in its inventory.
func ReadLinkedInput(ctx context.Context, options Options, path string, limit int64) (data []byte, resultErr error) {
	if !slices.ContainsFunc(slices.Concat(options.Roots, options.ShallowRoots), func(root string) bool { return Within(root, path) }) {
		return nil, failure(contract.CodePermissionDenied, nil)
	}
	// Without scan scopes, every step needs the link authority.
	scan := scanner{ctx: ctx, options: options}
	defer func() {
		resultErr = errors.Join(resultErr, scan.closeLinkRoot(resultErr == nil))
		if resultErr != nil {
			data = nil
		}
	}()
	resolver := pathResolver{scanner: &scan}
	defer func() { resultErr = errors.Join(resultErr, resolver.finish(resultErr == nil)) }()
	cursor, pending, err := resolver.anchor(path, nil)
	if err != nil {
		return nil, err
	}
	resolved, err := resolver.resolve(cursor, pending, false)
	if err != nil {
		return nil, err
	}
	data, _, err = safefs.ReadFile(ctx, resolved.parent, resolved.name, limit)
	return data, err
}
