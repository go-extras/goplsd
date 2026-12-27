package watch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	slashpath "path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// A scan lists what the Go command can use. It leaves out directories whose
// names begin with a dot, which "./..." ignores, and other checkouts below a
// root, such as the worktrees of coding agents. They often hold many times more
// files than the checkout itself. A root inside such a directory, a hidden
// directory that a //go:embed pattern selects and a directory that an inclusion
// filter names are listed. The Go command does not embed files of another module.
//
// The snapshot keeps an entry for such a directory, but none for its content.
// The entry has a fixed digest, so a check of an unchanged tree only has to
// confirm that the directory is still there.

// directoryNotListed is the digest of a directory entry without content.
var directoryNotListed = sha256.Sum256([]byte("goplsd: this directory was not listed"))

// contentNotRead begins the digest of a file entry that only records a size.
var contentNotRead = sha256.Sum256([]byte("goplsd: this file was not read"))

// maxIrrelevantBytes is the size up to which the scan reads a file that cannot
// decide what the Go command loads. Larger ones, such as built programs and
// videos, are observed by size and time. They do not count against MaxBytes.
// The same applies to a smaller one that changes while the scan reads it.
const maxIrrelevantBytes = 1 << 20

func sizeDigest(size int64) [sha256.Size]byte {
	digest := contentNotRead
	// #nosec G115 -- regular file sizes are not negative.
	binary.BigEndian.PutUint64(digest[sha256.Size-8:], uint64(size))
	return digest
}

// NotListed reports a directory whose content the scan left out.
func (f Fingerprint) NotListed() bool {
	return f.Mode.IsDir() && f.Digest == directoryNotListed
}

// NotRead reports a file that the scan observed by size and time only.
func (f Fingerprint) NotRead() bool {
	return f.Mode.IsRegular() && bytes.Equal(f.Digest[:sha256.Size-8], contentNotRead[:sha256.Size-8])
}

// SameContent reports whether two observations of a path found the same content.
// For a file that the scan did not read, the time has to be the same, too.
func (f Fingerprint) SameContent(other Fingerprint) bool {
	return f.Digest == other.Digest && (!f.NotRead() || f.Modified.Equal(other.Modified))
}

// MatchesContent reports whether data can be the content of the observed file.
// The size is the only evidence for a file that the scan did not read.
func (f Fingerprint) MatchesContent(data []byte) bool {
	if f.NotRead() {
		return int64(len(data)) == f.Size
	}
	return sha256.Sum256(data) == f.Digest
}

// chargedBytes is the share of a file in MaxBytes.
func (f Fingerprint) chargedBytes() int64 {
	if f.NotRead() {
		return 0
	}
	return f.Size
}

func irrelevantContent(name string, size int64) bool {
	return size > maxIrrelevantBytes && !GoInputName(name)
}

func hiddenDirectory(path string) bool {
	return strings.HasPrefix(filepath.Base(path), ".")
}

// nestedCheckout reports whether an open directory is a checkout of its own.
// A linked worktree always is. A clone or a submodule needs its own module:
// without one, the Go command finds its packages in the enclosing module.
// A listed directory that becomes a checkout later stays listed until its list
// of names changes, because the proofs of an unchanged tree skip ".git".
func nestedCheckout(directory *os.Root) (bool, error) {
	present, common, err := gitMarker(directory)
	if err != nil || common != "" || !present {
		return common != "", err
	}
	_, err = directory.Lstat("go.mod")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// gitMarker looks for Git metadata in a directory. For a linked worktree, it
// also returns the metadata directory of the repository, with slashes. That
// path can be relative to the worktree.
func gitMarker(directory *os.Root) (present bool, common string, _ error) {
	marker, err := directory.Lstat(".git")
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if marker.Mode().IsRegular() && marker.Size() <= 4096 {
		data, err := directory.ReadFile(".git")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, "", err
		}
		if target := worktreeTarget(data); target != "" {
			common = slashpath.Dir(slashpath.Dir(target))
		}
	}
	return true, common, nil
}

// worktreeTarget returns the directory that Git keeps for a linked worktree,
// from the .git file of the worktree. The result is "" for other checkouts.
func worktreeTarget(marker []byte) string {
	target, ok := strings.CutPrefix(string(marker), "gitdir:")
	target = filepath.ToSlash(strings.TrimSpace(target))
	if !ok || slashpath.Base(slashpath.Dir(target)) != "worktrees" {
		return ""
	}
	return target
}

// WorktreeGitDirectory returns the directory that the repository keeps for a
// linked worktree. Git removes it with the worktree. The result is "" if path
// is not the root of a linked worktree.
func WorktreeGitDirectory(path string) (string, error) {
	linked, err := LinkedWorktree(path)
	if err != nil || !linked {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(path, ".git")) // #nosec G304 -- LinkedWorktree checked the file.
	if err != nil {
		return "", err
	}
	target := filepath.FromSlash(worktreeTarget(data))
	if target != "" && !filepath.IsAbs(target) {
		target = filepath.Join(path, target)
	}
	return target, nil
}

// LinkedWorktree reports whether path is the root directory of a linked
// worktree. A path that is missing or is not a directory is not one.
func LinkedWorktree(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && !info.IsDir() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	common, err := commonDirectory(path)
	return common != "", err
}

func commonDirectory(worktree string) (string, error) {
	directory, err := safefs.OpenRoot(worktree)
	if err != nil {
		return "", err
	}
	_, common, err := gitMarker(directory)
	return common, errors.Join(err, directory.Close())
}

// MainCheckoutPath returns the path in the main checkout that corresponds to a
// directory in a linked worktree, and the root of that worktree. It reads only
// the worktree, because the main checkout can be on another volume.
func MainCheckoutPath(directory string) (path, worktree string, ok bool) {
	for worktree = filepath.Clean(directory); ; worktree = filepath.Dir(worktree) {
		if _, err := os.Lstat(filepath.Join(worktree, ".git")); err == nil {
			break
		}
		if worktree == filepath.Dir(worktree) {
			return "", "", false
		}
	}
	common, err := commonDirectory(worktree)
	relative, relativeErr := filepath.Rel(worktree, directory)
	if err != nil || relativeErr != nil || slashpath.Base(common) != ".git" {
		return "", "", false
	}
	common = filepath.FromSlash(common)
	if !filepath.IsAbs(common) {
		common = filepath.Join(worktree, common)
	}
	return filepath.Join(filepath.Dir(common), relative), worktree, true
}

// stillNested checks the reason for leaving a directory out again. The parent
// listing alone does not show that its Git metadata has gone.
func stillNested(options Options, directory string) bool {
	for _, root := range options.Roots {
		root = filepath.Clean(root)
		if !Within(root, directory) {
			continue
		}
		relative, err := filepath.Rel(root, directory)
		if err != nil {
			return false
		}
		opened, err := safefs.OpenRoot(filepath.Join(options.bindings[root].physical, relative))
		if err != nil {
			return false
		}
		nested, err := nestedCheckout(opened)
		return opened.Close() == nil && err == nil && nested
	}
	return false
}

// checkoutsStillNested reports whether every directory that previous left out
// as another checkout still is one.
func checkoutsStillNested(options Options, previous Snapshot) bool {
	return !slices.ContainsFunc(previous.notListed, func(directory string) bool {
		return !hiddenDirectory(directory) && !stillNested(options, directory)
	})
}

// LeavesOut reports whether path is a directory without a listing or is below
// one. A read root inside such a directory is listed on its own.
func (s Snapshot) LeavesOut(path string) bool {
	return slices.ContainsFunc(s.notListed, func(directory string) bool {
		if !Within(directory, path) {
			return false
		}
		for root := range s.Roots {
			if Within(directory, root) && Within(root, path) {
				return false
			}
		}
		return true
	})
}

// namedByFilter reports whether a directory filter such as "+.github" asks for
// a directory that the scan would leave out.
func (s *scanner) namedByFilter(logical string) bool {
	return s.filters.nameDirectory(s.options, logical)
}

func (s directoryFilters) nameDirectory(options Options, logical string) bool {
	roots := options.Roots
	if options.FilterRoot != "" {
		roots = []string{options.FilterRoot}
	}
	return slices.ContainsFunc(roots, func(root string) bool {
		relative, err := filepath.Rel(root, logical)
		return err == nil && filepath.IsLocal(relative) && s.names(filepath.ToSlash(relative))
	})
}

// leaveCheckoutOut records an open directory without its content if it is
// another checkout.
func (s *scanner) leaveCheckoutOut(directory *os.Root, info fs.FileInfo, logical, physical string) (bool, error) {
	nested, err := nestedCheckout(directory)
	if err == nil && nested && s.namedByFilter(logical) {
		return false, nil
	}
	if err == nil && nested && s.journal != nil {
		// The journal has to notice when the Git metadata goes away.
		s.journal.watchOpenedDirectory(physical, info)
		nested, err = nestedCheckout(directory)
	}
	if err != nil {
		return false, failure(contract.CodeNotReady, err)
	}
	if !nested {
		return false, nil
	}
	return true, s.addNotListed(logical, info)
}

func (s *scanner) addNotListed(logical string, info fs.FileInfo) error {
	if s.initial != nil {
		if err := s.initial.reserve(0); err != nil {
			return err
		}
	}
	return s.add(logical, Fingerprint{Mode: info.Mode(), Digest: directoryNotListed})
}

// addNotRead records a file by its size and time.
func (s *scanner) addNotRead(parent *os.Root, name, logical, physical string, info fs.FileInfo) error {
	file := Fingerprint{Digest: sizeDigest(info.Size()), Size: info.Size(), Mode: info.Mode(), Modified: info.ModTime()}
	if err := s.add(logical, file); err != nil {
		return err
	}
	return s.watchFile(parent, name, logical, physical, info, info, file)
}

// hiddenAndNotListed returns the directories without a listing, and the hidden
// ones that have a listing.
func hiddenAndNotListed(entries map[string]Fingerprint, paths []string) (notListed, hidden []string) {
	for _, path := range paths {
		switch entry := entries[path]; {
		case !entry.Mode.IsDir():
		case entry.NotListed():
			notListed = append(notListed, path)
		case hiddenDirectory(path):
			hidden = append(hidden, path)
		}
	}
	return notListed, hidden
}

// listEmbedded walks the hidden directories without a listing that a //go:embed
// pattern selects. The walk can meet further ones below them.
func (s *scanner) listEmbedded(previous Snapshot) error {
	// The previous scan has answered this for the files and directories that
	// did not change since.
	settled := make(map[string]bool, len(previous.notListed))
	for _, directory := range previous.notListed {
		settled[directory] = true
	}
	checkouts := make(map[string]bool)
	for {
		var directories []string
		for path, entry := range s.result.Entries {
			if entry.NotListed() && hiddenDirectory(path) && !checkouts[path] {
				directories = append(directories, path)
			}
		}
		for _, path := range previous.notListed {
			if s.inDeferredSubtree(path) && hiddenDirectory(path) && !checkouts[path] {
				directories = append(directories, path)
			}
		}
		if len(directories) == 0 {
			return nil
		}
		slices.Sort(directories)
		selected, err := s.embeddedDirectories(directories, settled)
		if err != nil || len(selected) == 0 {
			return err
		}
		// A directory in a retained subtree has to become an ordinary entry
		// before the walk can replace it.
		s.materializeSubtrees()
		for _, directory := range selected {
			listed, err := s.listDirectory(directory)
			if err != nil {
				return err
			}
			checkouts[directory] = !listed
		}
	}
}

// embeddedDirectories returns the directories that an embed pattern of a Go
// source in an enclosing directory selects or enters.
func (s *scanner) embeddedDirectories(directories []string, settled map[string]bool) (selected []string, resultErr error) {
	enclosing := make(map[string]bool)
	for _, directory := range directories {
		for parent := filepath.Dir(directory); !enclosing[parent] && slices.ContainsFunc(s.options.Roots, func(root string) bool {
			return Within(root, parent)
		}); parent = filepath.Dir(parent) {
			enclosing[parent] = true
		}
	}
	var reader *selectedSourceReader
	defer func() {
		if reader != nil {
			resultErr = errors.Join(resultErr, reader.close())
		}
	}()
	for source, entry := range s.result.Entries {
		if !enclosing[filepath.Dir(source)] || !embedSource(source, entry) {
			continue
		}
		before, known := s.previous[source]
		unchanged := known && before.SameObservation(entry)
		open := slices.DeleteFunc(slices.Clone(directories), func(directory string) bool {
			return !Within(filepath.Dir(source), directory) || unchanged && settled[directory] || slices.Contains(selected, directory)
		})
		if len(open) == 0 {
			continue
		}
		if reader == nil {
			var err error
			if reader, err = openSelectedSources(s.ctx, s.options, s.result); err != nil {
				return nil, err
			}
		}
		data, err := savedGoSource(s.ctx, s.result, reader, source, s.options.MaxBytes)
		if err != nil {
			// The scan has just read this file, so it has changed since.
			return nil, failure(contract.CodeNotReady, err)
		}
		// A directive that cannot be parsed selects nothing. The Go command
		// reports it, and its repair is a change of this file.
		patterns, _ := embedPatterns(data)
		for _, directory := range open {
			if embedsReach(patterns, source, directory) {
				selected = append(selected, directory)
			}
		}
	}
	slices.Sort(selected)
	return selected, nil
}

// listDirectory walks a directory without a listing, unless it is a checkout.
func (s *scanner) listDirectory(directory string) (listed bool, resultErr error) {
	var base *scanScope
	for i := range s.options.Roots {
		scope := &s.scopes[i]
		if Within(scope.logical, directory) && (base == nil || len(scope.logical) > len(base.logical)) {
			base = scope
		}
	}
	if base == nil {
		return false, failure(contract.CodeUnavailableRoot, nil)
	}
	name, err := filepath.Rel(base.logical, directory)
	if err != nil {
		return false, failure(contract.CodeUnavailableRoot, err)
	}
	opened, err := base.base.root.OpenRoot(name)
	if err != nil {
		return false, failure(contract.CodeNotReady, err)
	}
	nested, err := nestedCheckout(opened)
	if err := errors.Join(err, opened.Close()); err != nil {
		return false, failure(contract.CodeNotReady, err)
	}
	if nested {
		return false, nil
	}
	s.embedded = append(s.embedded, directory)
	// Without ancestors, the walk treats the directory like a scope root.
	return true, s.walk(base.base.root, name, directory, filepath.Join(base.physical, name), nil, false, 0)
}

// embedSource reports whether an inventoried file can have an embed directive.
// A header proof exists only for a file that does not import embed.
func embedSource(path string, entry Fingerprint) bool {
	return entry.Mode.IsRegular() && entry.HeaderBytes == 0 && filepath.Ext(path) == ".go" && !hiddenGoName(filepath.Base(path))
}

// savedGoSource reads a source as the snapshot observed it.
func savedGoSource(ctx context.Context, snapshot Snapshot, reader *selectedSourceReader, path string, maxBytes int64) ([]byte, error) {
	if _, linked := snapshot.LinkedFile(path); linked {
		source, err := readLinkedSource(ctx, snapshot, path, maxBytes)
		return source.Data, err
	}
	source, err := reader.read(path, maxBytes)
	return source.Data, err
}

func embedsReach(patterns []string, source, directory string) bool {
	relative, err := filepath.Rel(filepath.Dir(source), directory)
	return err == nil && slices.ContainsFunc(patterns, func(pattern string) bool {
		return embedReaches(pattern, filepath.ToSlash(relative))
	})
}

// embedReaches reports whether a pattern, relative to its package directory,
// can select a file below the slash-separated relative directory.
func embedReaches(pattern, directory string) bool {
	pattern, all := strings.CutPrefix(pattern, "all:")
	elements, names := strings.Split(pattern, "/"), strings.Split(directory, "/")
	shared := min(len(elements), len(names))
	for i := range shared {
		if matched, err := slashpath.Match(elements[i], names[i]); err != nil || !matched {
			return false
		}
	}
	// A pattern for a parent directory skips hidden names below it.
	return all || !slices.ContainsFunc(names[shared:], hiddenGoName)
}

// hiddenBelow returns the hidden directories below the directory of a source.
func hiddenBelow(directories []string, source string) (below []string) {
	for _, directory := range directories {
		if hiddenDirectory(directory) && directory != filepath.Dir(source) && Within(filepath.Dir(source), directory) {
			below = append(below, directory)
		}
	}
	return below
}

// embedsBelow reports whether an embed pattern of a source could select a hidden
// directory.
func (s Snapshot) embedsBelow(source string) bool {
	return filepath.Ext(source) == ".go" && !hiddenGoName(filepath.Base(source)) &&
		len(hiddenBelow(s.notListed, source))+len(hiddenBelow(s.hidden, source)) != 0
}

// changesListing reports whether data, the new content of a source, can select
// other directories than its old content. Only the ordinary walk can list one or
// leave it out, so an edit like that cannot take a shortcut.
func (s Snapshot) changesListing(options Options, source string, data []byte) bool {
	patterns, _ := embedPatterns(data)
	selects := func(directory string) bool { return embedsReach(patterns, source, directory) }
	if slices.ContainsFunc(hiddenBelow(s.notListed, source), selects) {
		return true
	}
	// Another source can still select a listed directory, but that is rare.
	return slices.ContainsFunc(hiddenBelow(s.hidden, source), func(directory string) bool {
		if selects(directory) {
			return false
		}
		filters, err := parseFilters(options.Filters)
		return err != nil || !filters.nameDirectory(options, directory)
	})
}

// editChangesListing reads a source that the snapshot has just observed.
func (s Snapshot) editChangesListing(ctx context.Context, options Options, source string) (changes bool) {
	if !s.embedsBelow(source) {
		return false
	}
	reader, err := openSelectedSources(ctx, options, s)
	if err != nil {
		return true
	}
	defer func() { changes = reader.close() != nil || changes }()
	data, err := savedGoSource(ctx, s, reader, source, options.MaxBytes)
	return err != nil || s.changesListing(options, source, data)
}
