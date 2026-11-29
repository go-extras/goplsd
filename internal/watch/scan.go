package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

type scanRoot struct {
	root     *os.Root
	physical string
}

type scanScope struct {
	logical, physical string
	base              scanRoot
	name              string
}

type scanner struct {
	ctx       context.Context
	options   Options
	filters   []directoryFilter
	result    Snapshot
	scopes    []scanScope
	traversed map[string]bool
}

// Scan reads through checked directory handles and their relative descendants.
// Explicit configuration trees bypass filters, while mandatory exclusions and
// the original physical-root authorities remain in force in every pass.
func Scan(ctx context.Context, options Options) (_ Snapshot, resultErr error) {
	options, err := Pin(options)
	if err != nil {
		return Snapshot{}, err
	}
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return Snapshot{}, err
	}
	s := &scanner{ctx: ctx, options: options, filters: filters, result: Snapshot{Entries: make(map[string]Fingerprint), Roots: make(map[string]RootIdentity)}, traversed: make(map[string]bool)}
	roots := make(map[string]scanRoot, len(options.bindings))
	defer func() {
		for _, root := range roots {
			resultErr = errors.Join(resultErr, root.root.Close())
		}
	}()
	for path, binding := range options.bindings {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, failure(contextCode(err), err)
		}
		physical, err := filepath.EvalSymlinks(path)
		if err != nil || physical != binding.physical {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
		root, err := safefs.OpenRoot(physical)
		if err != nil {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
		roots[path] = scanRoot{root, physical}
		info, err := root.Stat(".")
		if err != nil || !os.SameFile(binding.info, info) {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
	}
	for _, path := range options.Roots {
		path = filepath.Clean(path)
		base := roots[path]
		s.result.Roots[path] = RootIdentity{Physical: base.physical, Info: options.bindings[path].info}
		s.scopes = append(s.scopes, scanScope{path, base.physical, base, "."})
	}
	for _, path := range options.IdentityRoots {
		path = filepath.Clean(path)
		binding := options.bindings[path]
		s.result.Roots[path] = RootIdentity{Physical: binding.physical, Info: binding.info}
	}
	for _, path := range options.Files {
		path = filepath.Clean(path)
		basePath := options.configurationBases[path]
		base := roots[basePath]
		name, err := filepath.Rel(basePath, path)
		if err != nil {
			return Snapshot{}, failure(contract.CodeInvalidConfiguration, err)
		}
		s.scopes = append(s.scopes, scanScope{path, filepath.Join(base.physical, name), base, name})
	}
	for index, scope := range s.scopes {
		forced := index >= len(options.Roots)
		if err := s.walkPath(scope.base.root, scope.name, scope.logical, scope.physical, nil, forced, 0, forced); err != nil {
			return Snapshot{}, err
		}
	}
	// A renamed root still has a safe descriptor, but no longer denotes the
	// configured pathname. Refuse to publish its contents as a current snapshot.
	for path, binding := range options.bindings {
		physical, err := filepath.EvalSymlinks(path)
		if err != nil || physical != binding.physical {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
		info, err := rootInfo(physical)
		if err != nil || !os.SameFile(binding.info, info) {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
	}
	paths := make([]string, 0, len(s.result.Entries))
	for path := range s.result.Entries {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	hash := sha256.New()
	for _, path := range paths {
		entry := s.result.Entries[path]
		if _, err := fmt.Fprintf(hash, "%d:%s:%x:%d:%d:%d:%s\n", len(path), path, entry.Digest, entry.Size, entry.Mode, entry.Modified.UnixNano(), entry.DirectoryIdentity); err != nil {
			return Snapshot{}, failure(contract.CodeBackendFailure, err)
		}
	}
	s.result.Revision = hex.EncodeToString(hash.Sum(nil))
	return s.result, nil
}

func (s *scanner) add(path string, fingerprint Fingerprint) error {
	if _, exists := s.result.Entries[path]; !exists && len(s.result.Entries) >= s.options.MaxFiles {
		return failure(contract.CodeResourceExhausted, nil)
	}
	s.result.Entries[path] = fingerprint
	return nil
}

func (s *scanner) walk(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int) error {
	return s.walkPath(parent, name, logical, physical, ancestors, forced, links, false)
}

func (s *scanner) walkPath(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int, missingRoot bool) (resultErr error) {
	if err := s.ctx.Err(); err != nil {
		return failure(contextCode(err), err)
	}
	if excludedRoot(s.options, logical) || excludedRoot(s.options, physical) {
		return nil
	}
	filterRoots := s.options.Roots
	if s.options.FilterRoot != "" {
		filterRoots = []string{s.options.FilterRoot}
	}
	include, descend := filterPath(filterRoots, s.filters, logical)
	if forced {
		include, descend = true, true
	}
	if !include && !descend {
		return nil // A fully pruned link need not resolve or grant target authority.
	}
	if wasForced, visited := s.traversed[logical]; visited && (!forced || wasForced) {
		return nil
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		return s.walkIntermediate(parent, name, logical, physical, ancestors, forced, links, missingRoot)
	}
	info, err := parent.Lstat(name)
	if err != nil {
		if missingRoot && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return failure(contract.CodeUnavailableRoot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if links >= 40 {
			return failure(contract.CodeInvalidConfiguration, nil)
		}
		target, err := parent.Readlink(name)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(physical), resolved)
		}
		owner, relative, canonical, ok := s.authority(filepath.Clean(resolved))
		if !ok || excludedRoot(s.options, canonical) {
			return failure(contract.CodePermissionDenied, nil)
		}
		if err := s.walk(owner, relative, logical, canonical, ancestors, forced, links+1); err != nil {
			return err
		}
		afterTarget, err := parent.Readlink(name)
		if err != nil || afterTarget != target {
			return failure(contract.CodeNotReady, err)
		}
		return unchangedEntry(parent, name, info)
	}
	if !info.IsDir() && !include {
		return nil
	}
	if info.IsDir() {
		directory, opened, err := safefs.OpenDirectory(parent, name)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
		if !os.SameFile(info, opened) {
			return failure(contract.CodeNotReady, nil)
		}
		for _, ancestor := range ancestors {
			if os.SameFile(ancestor, opened) {
				return failure(contract.CodeInvalidConfiguration, nil)
			}
		}
		if include {
			identity, err := directoryIdentity(directory, opened)
			if err != nil {
				return failure(contract.CodeUnavailableRoot, err)
			}
			if err := s.add(logical, Fingerprint{Mode: opened.Mode(), DirectoryIdentity: identity}); err != nil {
				return err
			}
		}
		err = readDirectory(directory, func(entry fs.DirEntry) error {
			if entry.Name() == ".git" {
				return nil
			}
			return s.walk(directory, entry.Name(), filepath.Join(logical, entry.Name()), filepath.Join(physical, entry.Name()), append(ancestors, opened), forced, 0)
		})
		if err != nil {
			return err
		}
		if err := unchangedEntry(parent, name, opened); err != nil {
			return err
		}
		s.traversed[logical] = forced
		return nil
	}
	if _, exists := s.result.Entries[logical]; exists {
		return nil
	}
	if !info.Mode().IsRegular() {
		return failure(contract.CodePermissionDenied, nil)
	}
	if len(s.result.Entries) >= s.options.MaxFiles {
		return failure(contract.CodeResourceExhausted, nil)
	}
	digest, after, err := safefs.HashFile(s.ctx, parent, name, s.options.MaxBytes-s.result.Bytes)
	if err != nil {
		code := contract.CodeUnavailableRoot
		switch {
		case errors.Is(err, safefs.ErrTooLarge):
			code = contract.CodeResourceExhausted
		case errors.Is(err, safefs.ErrNotRegular):
			code = contract.CodePermissionDenied
		case errors.Is(err, safefs.ErrChanged):
			code = contract.CodeNotReady
		case s.ctx.Err() != nil:
			code = contextCode(s.ctx.Err())
		}
		return failure(code, err)
	}
	if !os.SameFile(info, after) {
		return failure(contract.CodeNotReady, nil)
	}
	if err := unchangedEntry(parent, name, after); err != nil {
		return err
	}
	if err := s.add(logical, Fingerprint{Digest: digest, Size: after.Size(), Mode: after.Mode(), Modified: after.ModTime()}); err != nil {
		return err
	}
	s.result.Bytes += after.Size()
	return nil
}

// walkIntermediate never lets Root.Lstat or Root.OpenRoot silently resolve a
// multi-component name. Every intermediate link is checked against the same
// pinned scopes and mandatory checkout exclusions as a final link.
func (s *scanner) walkIntermediate(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int, missingRoot bool) (resultErr error) {
	first, rest, _ := strings.Cut(name, string(os.PathSeparator))
	prefix := physical
	for range strings.SplitSeq(rest, string(os.PathSeparator)) {
		prefix = filepath.Dir(prefix)
	}
	if excludedRoot(s.options, prefix) {
		return failure(contract.CodePermissionDenied, nil)
	}
	info, err := parent.Lstat(first)
	if err != nil {
		if missingRoot && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return failure(contract.CodeUnavailableRoot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if links >= 40 {
			return failure(contract.CodeInvalidConfiguration, nil)
		}
		target, err := parent.Readlink(first)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		resolved := target
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(filepath.Dir(prefix), resolved)
		}
		owner, relative, canonical, ok := s.authority(filepath.Join(resolved, rest))
		if !ok || excludedRoot(s.options, canonical) {
			return failure(contract.CodePermissionDenied, nil)
		}
		if err := s.walkPath(owner, relative, logical, canonical, ancestors, forced, links+1, missingRoot); err != nil {
			return err
		}
		after, err := parent.Readlink(first)
		if err != nil || after != target {
			return failure(contract.CodeNotReady, err)
		}
		return unchangedEntry(parent, first, info)
	}
	if !info.IsDir() {
		return failure(contract.CodePermissionDenied, nil)
	}
	directory, opened, err := safefs.OpenDirectory(parent, first)
	if err != nil {
		return failure(contract.CodeUnavailableRoot, err)
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	if !os.SameFile(info, opened) {
		return failure(contract.CodeNotReady, nil)
	}
	if err := s.walkPath(directory, rest, logical, physical, ancestors, forced, links, missingRoot); err != nil {
		return err
	}
	return unchangedEntry(parent, first, opened)
}

// authority resolves a link only through an already opened explicit source or
// configuration scope. A link cannot widen scope by changing pathname parents.
func (s *scanner) authority(path string) (*os.Root, string, string, bool) {
	for _, scope := range s.scopes {
		for _, prefix := range []string{scope.physical, scope.logical} {
			if !Within(prefix, path) {
				continue
			}
			relative, err := filepath.Rel(prefix, path)
			if err != nil {
				continue
			}
			name := filepath.Join(scope.name, relative)
			return scope.base.root, name, filepath.Join(scope.physical, relative), true
		}
	}
	return nil, "", "", false
}

func unchangedEntry(parent *os.Root, name string, expected fs.FileInfo) error {
	after, err := parent.Lstat(name)
	if err != nil || !os.SameFile(expected, after) || expected.Mode() != after.Mode() {
		return failure(contract.CodeNotReady, err)
	}
	return nil
}

func readDirectory(root *os.Root, visit func(fs.DirEntry) error) (err error) {
	directory, err := root.Open(".")
	if err != nil {
		return failure(contract.CodeUnavailableRoot, err)
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	for {
		entries, readErr := directory.ReadDir(128)
		for _, entry := range entries {
			if err := visit(entry); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return failure(contract.CodeUnavailableRoot, readErr)
		}
	}
}
