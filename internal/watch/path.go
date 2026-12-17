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
	visited      []*directoryCursor // Directories that this resolution used.
	linked       bool               // The resolution uses the checkout's link authority.
	checkout     map[string]bool    // Physical directories proven to belong to the checkout.
	unmarked     []unmarkedDirectory
}

type resolvedPath struct {
	parent   *os.Root
	name     string
	physical string
	missing  bool
	file     bool        // The path names a regular file.
	linked   fs.FileInfo // The checked file when only the link authority covers it.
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
	if resolver.links != links {
		s.result.HasAliases = true
		if !location.file || GoInputName(filepath.Base(logical)) {
			target := ""
			if !location.file && physical == logical && links == 0 && resolver.links == 1 &&
				len(resolver.observations) == 2 && resolver.observations[0].name == name &&
				resolver.observations[0].target == filepath.Base(location.physical) &&
				filepath.Dir(logical) == filepath.Dir(location.physical) {
				target = location.physical
			}
			s.result.recordGoLink(logical, target)
		}
		s.result.GoAliases = s.result.GoAliases || GoInputName(filepath.Base(logical)) ||
			!location.file && !s.insideTestdata(logical)
	}
	if location.linked != nil {
		return s.walkLinkedFile(location, logical, forced)
	}
	return s.walkPath(location.parent, location.name, logical, location.physical, ancestors, forced, resolver.links, false, false)
}

// insideTestdata identifies a fixture directory below each enclosing scan
// root. Go's wildcard discovery skips those paths. The walk still checks
// linked descendants for files an explicit import or module selection can use.
func (s *scanner) insideTestdata(path string) bool {
	found := false
	for _, root := range s.options.Roots {
		relative, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(relative) {
			continue
		}
		if !slices.Contains(pathComponents(filepath.Dir(relative)), "testdata") {
			return false
		}
		found = true
	}
	return found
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
		if cursor.root != nil {
			if err := r.visit(cursor); err != nil {
				return resolvedPath{}, err
			}
		}
		if len(pending) == 0 {
			// The link authority covers regular files only.
			if r.linked || !r.scanner.canRead(cursor.physical) {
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
		if excludedRoot(r.scanner.options, candidate) {
			return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
		}
		if !r.scanner.canTraverse(candidate) {
			if err := r.useLinks(); err != nil {
				return resolvedPath{}, err
			}
		}
		if r.linked && r.scanner.linksRefuse(candidate) {
			return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
		}
		// Every entry that decides this resolution lies in a directory that the
		// journal watches from before the lookup.
		if journal := r.scanner.journal; journal != nil {
			journal.watchDirectoryFor(cursor.physical, component)
		}
		info, err := cursor.root.Lstat(component)
		if err != nil {
			if missingRoot && errors.Is(err, os.ErrNotExist) {
				return resolvedPath{missing: true}, nil
			}
			return resolvedPath{}, failure(contract.CodeUnavailableRoot, err)
		}
		if r.linked {
			if err := withoutGitIdentity(cursor.root, info); err != nil {
				return resolvedPath{}, err
			}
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
			resolved := resolvedPath{parent: cursor.root, name: component, physical: candidate, file: info.Mode().IsRegular()}
			if r.linked && info.Mode().IsRegular() {
				resolved.linked = info
			} else if r.linked || !r.scanner.canRead(candidate) {
				return resolvedPath{}, failure(contract.CodePermissionDenied, nil)
			}
			r.observations = append(r.observations, pathObservation{parent: cursor.root, name: component, info: info})
			return resolved, nil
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

// GoInputName reports whether a file of this name can decide which packages the
// Go command finds and what it reads for them: a source file that go/build
// considers, or a module or workspace declaration. An embedded file does not
// count, because its content is covered by the digest of its own entry.
func GoInputName(name string) bool {
	if name == "modules.txt" {
		return true
	}
	switch filepath.Ext(name) {
	case ".mod", ".sum", ".work":
		return true
	case ".go", ".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90",
		".s", ".S", ".sx", ".swig", ".swigcxx", ".syso":
		return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
	}
	return false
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
	match := func(base scanRoot) bool {
		longer := false
		for _, prefix := range []string{base.physical, base.logical} {
			if !samePathComponent(volume, filepath.VolumeName(prefix)) {
				continue
			}
			consumed, ok := componentPrefix(pathComponents(prefix), components)
			if ok && consumed > matched {
				selected, remaining, matched, longer = &base, components[consumed:], consumed, true
			}
		}
		return longer
	}
	for _, scope := range r.scanner.scopes {
		match(scope.base)
	}
	// The checkout handle is only a position for further steps. canTraverse
	// and the link authority still decide about every entry below it.
	if binding := r.scanner.options.linkBinding; binding.info != nil &&
		match(scanRoot{physical: binding.physical, logical: filepath.Clean(r.scanner.options.LinkRoot)}) {
		checkout, err := r.scanner.openLinkRoot()
		if err != nil {
			return nil, nil, err
		}
		selected = &checkout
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
		for _, directory := range r.unmarked {
			if markErr := withoutGitEntry(directory.root, directory.name); markErr != nil {
				// It became another checkout after the resolution accepted it.
				err = errors.Join(err, failure(contract.CodeNotReady, markErr))
			}
		}
	}
	for _, directory := range slices.Backward(r.opened) {
		err = errors.Join(err, directory.Close())
	}
	return err
}
