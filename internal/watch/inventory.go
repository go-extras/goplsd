// Package watch implements bounded, client-owned polling subscriptions. It
// intentionally does not depend on server-side fsnotify or repository ignores.
package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

type Options struct {
	Roots            []string
	Files            []string
	ExcludedRoots    []string
	Filters          []string
	FilterRoot       string
	MaxFiles         int
	MaxBytes         int64
	MaxRegistrations int
	bindings         map[string]rootBinding
}

type rootBinding struct {
	physical string
	info     fs.FileInfo
}

// Pin binds an inventory to the current physical root incarnations. A later
// root replacement or symlink retarget is an unavailable context, not a new
// implicitly authorized read scope. Existing logical aliases remain usable.
func Pin(options Options) (Options, error) {
	if err := validateOptions(options); err != nil {
		return Options{}, err
	}
	options = cloneOptions(options)
	if options.bindings != nil {
		return options, nil
	}
	options.bindings = make(map[string]rootBinding, len(options.Roots))
	for _, root := range options.Roots {
		physical, err := filepath.EvalSymlinks(root)
		if err != nil {
			return Options{}, failure(contract.CodeUnavailableRoot, err)
		}
		info, err := rootInfo(physical)
		if err != nil || !info.IsDir() || !os.SameFile(info, info) {
			return Options{}, failure(contract.CodeUnavailableRoot, err)
		}
		options.bindings[filepath.Clean(root)] = rootBinding{physical: physical, info: info}
	}
	return options, nil
}

// File.Stat materializes identity while the shared handle is open. On Windows,
// os.Stat defers identity lookup to SameFile, which opens a share-denying handle
// and may fail simply because another process is using this directory as cwd.
func rootInfo(path string) (fs.FileInfo, error) {
	// #nosec G304 -- The caller supplies a configured root or its resolved physical path; this handle only inspects metadata.
	directory, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, statErr := directory.Stat()
	return info, errors.Join(statErr, directory.Close())
}

type Fingerprint struct {
	Digest   [sha256.Size]byte
	Size     int64
	Mode     fs.FileMode
	Modified time.Time
}

type Snapshot struct {
	Entries  map[string]Fingerprint
	Revision string
	Bytes    int64
}

type Event struct {
	URI  string `json:"uri"`
	Type int    `json:"type"`
}

const (
	Created = 1
	Changed = 2
	Deleted = 3
)

func PathURI(path string) string {
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func URIPath(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "file" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Host != "" && u.Host != "localhost") {
		return "", failure(contract.CodeInvalidConfiguration, err)
	}
	path := filepath.FromSlash(u.Path)
	if runtime.GOOS == "windows" && len(path) > 2 && path[0] == '\\' && path[2] == ':' {
		path = path[1:]
	}
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", failure(contract.CodeInvalidConfiguration, nil)
	}
	return filepath.Clean(path), nil
}

// Within compares path components, never string prefixes. Inputs must already
// be canonical when it is used for an access decision.
func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func cloneOptions(o Options) Options {
	o.Roots = slices.Clone(o.Roots)
	o.Files = slices.Clone(o.Files)
	o.ExcludedRoots = slices.Clone(o.ExcludedRoots)
	o.Filters = slices.Clone(o.Filters)
	o.bindings = maps.Clone(o.bindings)
	return o
}

func validateOptions(o Options) error {
	if len(o.Roots) == 0 || o.MaxFiles <= 0 || o.MaxBytes <= 0 || o.MaxRegistrations <= 0 {
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	paths := append(append(slices.Clone(o.Roots), o.Files...), o.ExcludedRoots...)
	if o.FilterRoot != "" {
		paths = append(paths, o.FilterRoot)
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) {
			return failure(contract.CodeInvalidConfiguration, nil)
		}
	}
	return nil
}

// Scan includes all files, including ignored files and embed inputs. Bounds
// apply before reading file contents. Symlink targets must remain in the
// explicitly readable roots; a loop or inaccessible root is a visible failure.
func Scan(ctx context.Context, options Options) (Snapshot, error) {
	if err := validateOptions(options); err != nil {
		return Snapshot{}, err
	}
	result := Snapshot{Entries: make(map[string]Fingerprint)}
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return Snapshot{}, err
	}
	allowed := slices.Clone(options.Roots)
	for i, root := range allowed {
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
		if binding, pinned := options.bindings[filepath.Clean(root)]; pinned {
			current, err := rootInfo(canonical)
			if err != nil || canonical != binding.physical || !os.SameFile(binding.info, current) {
				return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
			}
		}
		allowed[i] = canonical
	}
	allowedFiles := make(map[string]bool)
	for _, file := range options.Files {
		canonical, err := filepath.EvalSymlinks(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
		}
		allowedFiles[canonical] = true
	}
	var walk func(string, string, map[string]bool, bool) error
	walk = func(path, physical string, ancestors map[string]bool, forced bool) error {
		if err := ctx.Err(); err != nil {
			return failure(contextCode(err), err)
		}
		if excludedRoot(options, path) {
			return nil
		}
		if _, exists := result.Entries[path]; exists {
			return nil
		}
		info, err := os.Lstat(physical)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(physical)
			if err != nil {
				return failure(contract.CodeUnavailableRoot, err)
			}
			if (!allowedFiles[target] && !slices.ContainsFunc(allowed, func(root string) bool { return Within(root, target) })) || excludedRoot(options, target) {
				return failure(contract.CodePermissionDenied, nil)
			}
			physical = target
			info, err = os.Stat(physical)
			if err != nil {
				return failure(contract.CodeUnavailableRoot, err)
			}
		}
		filterRoots := options.Roots
		if options.FilterRoot != "" {
			filterRoots = []string{options.FilterRoot}
		}
		include, descend := filterPath(filterRoots, filters, path)
		if forced {
			include, descend = true, true
		}
		if !include && (!info.IsDir() || !descend) {
			return nil
		}
		if len(result.Entries) >= options.MaxFiles {
			return failure(contract.CodeResourceExhausted, nil)
		}
		if info.IsDir() {
			if ancestors[physical] {
				return failure(contract.CodeInvalidConfiguration, nil)
			}
			if include {
				result.Entries[path] = Fingerprint{Mode: info.Mode()}
			}
			ancestors[physical] = true
			defer delete(ancestors, physical)
			return readDirectory(physical, func(entry fs.DirEntry) error {
				if entry.Name() == ".git" {
					return nil
				}
				return walk(filepath.Join(path, entry.Name()), filepath.Join(physical, entry.Name()), ancestors, forced)
			})
		}
		if !info.Mode().IsRegular() {
			return failure(contract.CodePermissionDenied, nil)
		}
		if info.Size() < 0 || info.Size() > options.MaxBytes-result.Bytes {
			return failure(contract.CodeResourceExhausted, nil)
		}
		// #nosec G304 -- The path is constrained by explicit roots and checked symlink targets; reads remain bounded.
		file, err := os.Open(physical)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(file, options.MaxBytes-result.Bytes+1))
		after, statErr := file.Stat()
		closeErr := file.Close()
		if err := errors.Join(copyErr, statErr, closeErr); err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		if n > options.MaxBytes-result.Bytes {
			return failure(contract.CodeResourceExhausted, nil)
		}
		if !os.SameFile(info, after) || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) || n != info.Size() {
			return failure(contract.CodeNotReady, nil)
		}
		var digest [sha256.Size]byte
		copy(digest[:], h.Sum(nil))
		result.Entries[path] = Fingerprint{Digest: digest, Size: n, Mode: info.Mode(), Modified: info.ModTime()}
		result.Bytes += n
		return nil
	}
	for i, root := range options.Roots {
		if err := walk(filepath.Clean(root), allowed[i], make(map[string]bool), false); err != nil {
			return Snapshot{}, err
		}
	}
	for _, file := range options.Files {
		if _, err := os.Lstat(file); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := walk(filepath.Clean(file), file, make(map[string]bool), true); err != nil {
			return Snapshot{}, err
		}
	}
	paths := make([]string, 0, len(result.Entries))
	for path := range result.Entries {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	h := sha256.New()
	for _, path := range paths {
		f := result.Entries[path]
		if _, err := fmt.Fprintf(h, "%d:%s:%x:%d:%d:%d\n", len(path), path, f.Digest, f.Size, f.Mode, f.Modified.UnixNano()); err != nil {
			return Snapshot{}, failure(contract.CodeBackendFailure, err)
		}
	}
	result.Revision = hex.EncodeToString(h.Sum(nil))
	return result, nil
}

// Read bounded batches so a large directory cannot allocate its entire listing
// before the inventory's file and byte admission checks run.
func readDirectory(path string, visit func(fs.DirEntry) error) (err error) {
	// #nosec G304 -- Scan has constrained this path to an explicitly readable root or configuration tree.
	directory, err := os.Open(path)
	if err != nil {
		return failure(contract.CodeUnavailableRoot, err)
	}
	defer func() {
		if closeErr := directory.Close(); closeErr != nil {
			err = errors.Join(err, failure(contract.CodeUnavailableRoot, closeErr))
		}
	}()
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

func excludedRoot(o Options, path string) bool {
	for _, root := range o.ExcludedRoots {
		if Within(root, path) {
			return true
		}
	}
	return false
}

type directoryFilter struct {
	include    bool
	pattern    string
	expression *regexp.Regexp
}

func parseFilters(values []string) ([]directoryFilter, error) {
	filters := make([]directoryFilter, 0, len(values))
	for _, value := range values {
		if len(value) == 0 || (value[0] != '+' && value[0] != '-') {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		pattern := strings.TrimSuffix(filepath.ToSlash(value[1:]), "/")
		if pattern == "" {
			pattern = "**"
		}
		expression, err := compileGlob(pattern)
		if err != nil {
			return nil, failure(contract.CodeInvalidConfiguration, err)
		}
		filters = append(filters, directoryFilter{include: value[0] == '+', pattern: pattern, expression: expression})
	}
	return filters, nil
}

// Exclusions prune subtrees unless a later inclusion may select a descendant.
// Matching ancestors implements gopls' ordered directory-prefix semantics.
func filterPath(roots []string, filters []directoryFilter, path string) (include, descend bool) {
	include = true
	for _, root := range roots {
		if !Within(root, path) {
			continue
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			continue
		}
		relative = filepath.ToSlash(relative)
		last := -1
		for i, filter := range filters {
			for candidate := relative; ; {
				if filter.expression.MatchString(candidate) {
					include, last = filter.include, i
					break
				}
				index := strings.LastIndexByte(candidate, '/')
				if index < 0 {
					break
				}
				candidate = candidate[:index]
			}
		}
		if include {
			return true, true
		}
		for _, filter := range filters[last+1:] {
			if !filter.include {
				continue
			}
			prefix := filter.pattern
			if index := strings.IndexAny(prefix, "*?[{"); index >= 0 {
				prefix = prefix[:index]
			}
			prefix = strings.TrimSuffix(prefix, "/")
			if prefix == "" || relative == "." || prefix == relative || strings.HasPrefix(prefix, relative+"/") || strings.HasPrefix(relative, prefix+"/") {
				descend = true
			}
		}
		return include, descend
	}
	return include, include
}

func Diff(before, after Snapshot) []Event {
	events := make([]Event, 0)
	for path, now := range after.Entries {
		old, exists := before.Entries[path]
		if !exists {
			events = append(events, Event{URI: PathURI(path), Type: Created})
		} else if old != now {
			events = append(events, Event{URI: PathURI(path), Type: Changed})
		}
	}
	for path := range before.Entries {
		if _, exists := after.Entries[path]; !exists {
			events = append(events, Event{URI: PathURI(path), Type: Deleted})
		}
	}
	slices.SortFunc(events, func(a, b Event) int { return strings.Compare(a.URI, b.URI) })
	return events
}

func failure(code contract.Code, cause error) error {
	return contract.NewError(code, contract.Identity{}, cause)
}
func contextCode(err error) contract.Code {
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.CodeTimeout
	}
	return contract.CodeCancelled
}
