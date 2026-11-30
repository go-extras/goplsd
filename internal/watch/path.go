package watch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// Traversal-only directories do not consume inventory entries. Give path
// resolution its own limits so repeated a/../ components cannot retain an
// unbounded number of handles even when the final inventory has one file.
const (
	maxResolutionDirectories = 128
	maxResolutionSteps       = 4096
)

// A cursor names an already resolved directory. Its parent is the physical
// parent reached during this traversal, not the lexical parent of a symlink.
// A nil root is only a coordinate used to select another pinned authority;
// unapproved ancestors are never opened to implement '..'.
type directoryCursor struct {
	root     *os.Root
	physical string
	parent   *directoryCursor
}

type pathObservation struct {
	parent *os.Root
	name   string
	info   fs.FileInfo
	target string
}

type pathResolver struct {
	scanner      *scanner
	opened       []*os.Root
	observations []pathObservation
	links        int
}

type resolvedPath struct {
	parent   *os.Root
	name     string
	physical string
	missing  bool
}

// walkResolved preserves the raw symlink components until the filesystem entry
// before each '..' has been resolved. In particular, filepath.Join, Clean and
// Rel must never receive an unresolved Unix link target as an authority input.
func (s *scanner) walkResolved(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int, missingRoot bool) (resultErr error) {
	parentPath := physical
	for range strings.SplitSeq(name, string(os.PathSeparator)) {
		parentPath = filepath.Dir(parentPath)
	}
	resolver := pathResolver{scanner: s, links: links}
	defer func() { resultErr = errors.Join(resultErr, resolver.finish(resultErr == nil)) }()
	location, err := resolver.resolve(&directoryCursor{root: parent, physical: parentPath}, pathComponents(name), missingRoot)
	if err != nil {
		return err
	}
	if location.missing {
		return nil
	}
	s.result.HasAliases = s.result.HasAliases || resolver.links != links
	return s.walkPath(location.parent, location.name, logical, location.physical, ancestors, forced, resolver.links, false, false)
}

func (r *pathResolver) resolve(cursor *directoryCursor, pending []string, missingRoot bool) (resolvedPath, error) {
	for steps := 0; ; steps++ {
		if err := r.scanner.ctx.Err(); err != nil {
			return resolvedPath{}, failure(contextCode(err), err)
		}
		if steps >= maxResolutionSteps {
			return resolvedPath{}, failure(contract.CodeResourceExhausted, nil)
		}
		if excludedRoot(r.scanner.options, cursor.physical) {
			return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
		}
		if len(pending) == 0 {
			if !r.scanner.canRead(cursor.physical) {
				return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
			}
			if cursor.root == nil {
				var err error
				cursor, pending, err = r.anchor(cursor.physical, nil)
				if err != nil {
					return resolvedPath{}, err
				}
				continue
			}
			return resolvedPath{parent: cursor.root, name: ".", physical: cursor.physical}, nil
		}
		component := pending[0]
		pending = pending[1:]
		switch component {
		case ".":
			continue
		case "..":
			if cursor.parent != nil {
				cursor = cursor.parent
			} else {
				cursor = &directoryCursor{physical: filepath.Dir(cursor.physical)}
			}
			continue
		}
		if cursor.root == nil {
			var err error
			cursor, pending, err = r.anchor(cursor.physical, append([]string{component}, pending...))
			if err != nil {
				return resolvedPath{}, err
			}
			continue
		}
		// Both operands are resolved coordinates or a single normal component.
		// This Join cannot erase a not-yet-observed filesystem entry.
		candidate := filepath.Join(cursor.physical, component)
		if excludedRoot(r.scanner.options, candidate) || !r.scanner.canTraverse(candidate) {
			return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
		}
		info, err := cursor.root.Lstat(component)
		if err != nil {
			if missingRoot && errors.Is(err, os.ErrNotExist) {
				return resolvedPath{missing: true}, nil
			}
			return resolvedPath{}, failure(contract.CodeUnavailableRoot, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if r.links >= 40 {
				return resolvedPath{}, failure(contract.CodeInvalidConfiguration, nil)
			}
			target, err := cursor.root.Readlink(component)
			if err != nil {
				return resolvedPath{}, failure(contract.CodeUnavailableRoot, err)
			}
			r.links++
			r.observations = append(r.observations, pathObservation{parent: cursor.root, name: component, info: info, target: target})
			if len(pending) == 0 {
				missingRoot = false
			}
			if runtime.GOOS == "windows" {
				// Windows resolves dot-dot lexically before following the link's
				// intermediate entries; Unix must retain the original ordering.
				target = filepath.Clean(target)
				if !filepath.IsAbs(target) && filepath.VolumeName(target) != "" {
					return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
				}
				if strings.HasPrefix(target, string(os.PathSeparator)) && filepath.VolumeName(target) == "" {
					target = filepath.VolumeName(cursor.physical) + target
				}
			}
			if filepath.IsAbs(target) {
				cursor, pending, err = r.anchor(target, pending)
				if err != nil {
					return resolvedPath{}, err
				}
			} else {
				pending = append(pathComponents(target), pending...)
			}
			continue
		}
		if len(pending) == 0 {
			if !r.scanner.canRead(candidate) {
				return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
			}
			r.observations = append(r.observations, pathObservation{parent: cursor.root, name: component, info: info})
			return resolvedPath{parent: cursor.root, name: component, physical: candidate}, nil
		}
		if !info.IsDir() {
			return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
		}
		if len(r.opened) >= maxResolutionDirectories {
			return resolvedPath{}, failure(contract.CodeResourceExhausted, nil)
		}
		directory, opened, err := safefs.OpenDirectory(cursor.root, component)
		if err != nil {
			return resolvedPath{}, failure(contract.CodeUnavailableRoot, err)
		}
		r.opened = append(r.opened, directory)
		if !os.SameFile(info, opened) {
			return resolvedPath{}, failure(contract.CodeNotReady, nil)
		}
		r.observations = append(r.observations, pathObservation{parent: cursor.root, name: component, info: opened})
		cursor = &directoryCursor{root: directory, physical: candidate, parent: cursor}
	}
}

// anchor consumes only a complete, already pinned root prefix. It never cleans
// unresolved '..', opens an unapproved ancestor, or turns a configuration's
// navigation handle into permission to read its sibling entries.
func (r *pathResolver) anchor(path string, suffix []string) (*directoryCursor, []string, error) {
	volume := filepath.VolumeName(path)
	components := append(pathComponents(path), suffix...)
	var selected *scanRoot
	var remaining []string
	matched := -1
	for _, scope := range r.scanner.scopes {
		for _, prefix := range []string{scope.base.physical, scope.base.logical} {
			if !samePathComponent(volume, filepath.VolumeName(prefix)) {
				continue
			}
			consumed, ok := componentPrefix(pathComponents(prefix), components)
			if ok && consumed > matched {
				base := scope.base
				selected, remaining, matched = &base, components[consumed:], consumed
			}
		}
	}
	if selected == nil || excludedRoot(r.scanner.options, selected.physical) || excludedRoot(r.scanner.options, selected.logical) {
		return nil, nil, failure(contract.CodePermissionDenied, nil)
	}
	return &directoryCursor{root: selected.root, physical: selected.physical}, remaining, nil
}

func (s *scanner) canRead(path string) bool {
	for _, scope := range s.scopes {
		if Within(scope.physical, path) {
			return true
		}
	}
	return false
}

func (s *scanner) canTraverse(path string) bool {
	for _, scope := range s.scopes {
		if Within(scope.physical, path) || Within(path, scope.physical) {
			return true
		}
	}
	return false
}

// Keep dot and dot-dot components intact. A trailing separator also requires a
// directory, represented as a final '.', rather than silently accepting a file.
func pathComponents(path string) []string {
	path = filepath.FromSlash(path)
	path = strings.TrimPrefix(path, filepath.VolumeName(path))
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == os.PathSeparator })
	if len(parts) != 0 && strings.HasSuffix(path, string(os.PathSeparator)) {
		parts = append(parts, ".")
	}
	return parts
}

func componentPrefix(prefix, path []string) (int, bool) {
	index := 0
	for _, component := range prefix {
		for index < len(path) && path[index] == "." {
			index++
		}
		if index == len(path) || !samePathComponent(component, path[index]) {
			return 0, false
		}
		index++
	}
	return index, true
}

func samePathComponent(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func (r *pathResolver) finish(verify bool) (err error) {
	if verify {
		for _, observation := range r.observations {
			if observation.info.Mode()&os.ModeSymlink != 0 {
				target, readErr := observation.parent.Readlink(observation.name)
				if readErr != nil || target != observation.target {
					err = errors.Join(err, failure(contract.CodeNotReady, readErr))
				}
			}
			err = errors.Join(err, unchangedEntry(observation.parent, observation.name, observation.info))
		}
	}
	for _, directory := range slices.Backward(r.opened) {
		err = errors.Join(err, directory.Close())
	}
	return err
}
