package watch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// ErrUnobservedSource identifies an existing file without a saved fingerprint.
var ErrUnobservedSource = errors.New("selected file was not observed")

// SavedSource contains bytes proven against a checkout inventory and their
// physical path. A linked file outside the read roots has only its link name,
// so Physical then repeats that name. ChargedBytes is the read's reserved byte
// budget, including when a file fails its proof after the read starts.
type SavedSource struct {
	Physical     string
	Data         []byte
	ChargedBytes int64
}

// ReadSelectedSource opens the read roots of an observed checkout and reads
// one saved file within that authority. It uses the same path resolution as
// the inventory, including directory filters and excluded worktrees.
func ReadSelectedSource(ctx context.Context, options Options, snapshot Snapshot, path string, maxBytes int64) (source SavedSource, resultErr error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || excludedRoot(options, path) || containsGitDirectory(path) {
		return SavedSource{}, failure(contract.CodePermissionDenied, nil)
	}
	permitted := slices.ContainsFunc(options.Roots, func(root string) bool {
		return Within(root, path) || Within(snapshot.Roots[root].Physical, path)
	})
	if !permitted {
		return SavedSource{}, failure(contract.CodePermissionDenied, nil)
	}
	if _, linked := snapshot.LinkedFile(path); linked {
		return readLinkedSource(ctx, snapshot, path, maxBytes)
	}
	reader, err := openSelectedSources(ctx, options, snapshot)
	if err != nil {
		return SavedSource{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, reader.close())
		if resultErr != nil {
			source.Physical, source.Data = "", nil
		}
	}()
	return reader.read(path, maxBytes)
}

func readLinkedSource(ctx context.Context, snapshot Snapshot, path string, maxBytes int64) (SavedSource, error) {
	data, _, err := snapshot.ReadAliasedFile(ctx, path, maxBytes)
	if errors.Is(err, safefs.ErrTooLarge) {
		return SavedSource{}, err
	}
	source := SavedSource{ChargedBytes: snapshot.Entries[path].Size}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The inventory observed this link and its target.
			err = safefs.ErrChanged
		}
		return source, err
	}
	source.Physical, source.Data = path, data
	return source, nil
}

type selectedSourceReader struct {
	scan     scanner
	snapshot Snapshot
}

// openSelectedSources opens deep read roots only. Edit roots and explicit
// configuration files do not grant reads.
func openSelectedSources(ctx context.Context, options Options, snapshot Snapshot) (_ *selectedSourceReader, resultErr error) {
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return nil, err
	}
	reader := &selectedSourceReader{scan: scanner{ctx: ctx, options: options, filters: filters}, snapshot: snapshot}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, reader.close())
		}
	}()
	for _, logical := range options.Roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		binding, ok := snapshot.Roots[logical]
		if !ok || binding.Info == nil || !filepath.IsAbs(binding.Physical) {
			return nil, failure(contract.CodePermissionDenied, nil)
		}
		if excludedRoot(options, logical) || excludedRoot(options, binding.Physical) {
			return nil, failure(contract.CodePermissionDenied, nil)
		}
		root, err := safefs.OpenRoot(binding.Physical)
		if err != nil {
			return nil, err
		}
		info, err := root.Stat(".")
		if err != nil || !os.SameFile(binding.Info, info) {
			return nil, errors.Join(err, safefs.ErrChanged, root.Close())
		}
		if fingerprint := snapshot.Entries[logical]; fingerprint.DirectoryIdentity != "" {
			identity, err := directoryIdentity(root, info)
			if err != nil || identity != fingerprint.DirectoryIdentity {
				return nil, errors.Join(err, safefs.ErrChanged, root.Close())
			}
		}
		base := scanRoot{root: root, logical: logical, physical: binding.Physical}
		reader.scan.scopes = append(reader.scan.scopes, scanScope{logical: logical, physical: binding.Physical, base: base})
	}
	return reader, nil
}

func (r *selectedSourceReader) close() (err error) {
	for _, scope := range r.scan.scopes {
		err = errors.Join(err, scope.base.root.Close())
	}
	r.scan.scopes = nil
	return err
}

func (r *selectedSourceReader) read(path string, maxBytes int64) (_ SavedSource, resultErr error) {
	if !r.selected(path) {
		return SavedSource{}, failure(contract.CodePermissionDenied, nil)
	}
	resolver := pathResolver{scanner: &r.scan}
	defer func() { resultErr = errors.Join(resultErr, resolver.finish(resultErr == nil)) }()
	cursor, pending, err := resolver.anchor(path, nil)
	if err != nil {
		return SavedSource{}, err
	}
	resolved, err := resolver.resolve(cursor, pending, true)
	if err != nil {
		return SavedSource{}, err
	}
	if resolved.missing {
		if _, observed := r.snapshot.Entries[path]; observed {
			return SavedSource{}, safefs.ErrChanged
		}
		return SavedSource{}, fs.ErrNotExist
	}
	if !r.selected(resolved.physical) {
		return SavedSource{}, failure(contract.CodePermissionDenied, nil)
	}
	// The physical endpoint itself needs a witness. A previously observed
	// alias cannot grant access to a newly resolved endpoint.
	fingerprint, observed := r.physicalFingerprint(resolved.physical)
	if !observed {
		info, err := resolved.parent.Lstat(resolved.name)
		if err != nil {
			return SavedSource{}, err
		}
		if !info.Mode().IsRegular() {
			return SavedSource{}, safefs.ErrNotRegular
		}
		return SavedSource{}, ErrUnobservedSource
	}
	if !fingerprint.Mode.IsRegular() {
		return SavedSource{}, safefs.ErrNotRegular
	}
	if fingerprint.Size > maxBytes {
		return SavedSource{}, safefs.ErrTooLarge
	}
	source := SavedSource{ChargedBytes: fingerprint.Size}
	data, info, err := safefs.ReadFile(r.scan.ctx, resolved.parent, resolved.name, fingerprint.Size)
	if errors.Is(err, safefs.ErrTooLarge) {
		return source, safefs.ErrChanged
	}
	if err != nil {
		return source, err
	}
	if info.Mode() != fingerprint.Mode || info.Size() != fingerprint.Size || !info.ModTime().Equal(fingerprint.Modified) ||
		fingerprint.HeaderBytes != 0 || !fingerprint.MatchesContent(data) {
		return source, safefs.ErrChanged
	}
	source.Physical, source.Data = resolved.physical, data
	return source, nil
}

func (r *selectedSourceReader) selected(path string) bool {
	options := r.scan.options
	if excludedRoot(options, path) || containsGitDirectory(path) {
		return false
	}
	if r.snapshot.LeavesOut(path) {
		return false
	}
	lexical := slices.ContainsFunc(r.scan.scopes, func(scope scanScope) bool {
		return Within(scope.logical, path) || Within(scope.physical, path)
	})
	if !lexical {
		return false
	}
	roots := options.Roots
	if options.FilterRoot != "" {
		roots = []string{options.FilterRoot}
	}
	include, _ := filterPath(roots, r.scan.filters, path)
	return include
}

func (r *selectedSourceReader) physicalFingerprint(path string) (Fingerprint, bool) {
	if fingerprint, ok := r.snapshot.Entries[path]; ok {
		return fingerprint, true
	}
	for _, scope := range r.scan.scopes {
		if scope.logical == scope.physical || !Within(scope.physical, path) {
			continue
		}
		relative, err := filepath.Rel(scope.physical, path)
		if err == nil && filepath.IsLocal(relative) {
			if fingerprint, ok := r.snapshot.Entries[filepath.Join(scope.logical, relative)]; ok {
				return fingerprint, true
			}
		}
	}
	return Fingerprint{}, false
}

func containsGitDirectory(path string) bool {
	return slices.ContainsFunc(pathComponents(path), func(part string) bool { return strings.EqualFold(part, ".git") })
}
