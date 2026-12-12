package watch

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
)

// A symbolic link selected by the inventory may name a regular file elsewhere
// in the same checkout (Options.LinkRoot). That file is then read under the
// name of its link. The directories on the way are opened by name only: they
// are never listed and do not become read roots.

// bindLinks pins the link authority apart from the root bindings. Those are
// opened and watched by every scan, while the checkout is needed only after a
// link has left the read roots.
func bindLinks(options *Options) error {
	if options.LinkRoot == "" {
		return nil
	}
	physical, err := filepath.EvalSymlinks(options.LinkRoot)
	if err != nil {
		return failure(contract.CodeUnavailableRoot, err)
	}
	info, err := rootInfo(physical)
	if err != nil || !info.IsDir() || !os.SameFile(info, info) {
		return failure(contract.CodeUnavailableRoot, err)
	}
	options.linkBinding = rootBinding{physical: physical, info: info}
	for _, excluded := range options.LinkExcludedRoots {
		excludedPhysical, err := physicalExclusion(excluded)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		options.excludedLinks = append(options.excludedLinks, filepath.Clean(excluded), excludedPhysical)
	}
	return nil
}

func (o Options) sameLinks(other Options) bool {
	if o.LinkRoot != other.LinkRoot || !slices.Equal(o.excludedLinks, other.excludedLinks) {
		return false
	}
	return o.LinkRoot == "" || o.linkBinding.physical == other.linkBinding.physical &&
		os.SameFile(o.linkBinding.info, other.linkBinding.info)
}

// openLinkRoot opens the pinned checkout on first use.
func (s *scanner) openLinkRoot() (scanRoot, error) {
	if s.linkRoot.root != nil {
		return s.linkRoot, nil
	}
	if s.options.LinkRoot == "" || s.options.linkBinding.info == nil {
		return scanRoot{}, failure(contract.CodePermissionDenied, nil)
	}
	path := filepath.Clean(s.options.LinkRoot)
	if _, err := checkPinnedPath(path, s.options.linkBinding); err != nil {
		return scanRoot{}, err
	}
	root, err := openScanRoot(path, s.options.linkBinding)
	if err != nil {
		return scanRoot{}, err
	}
	s.linkRoot = root
	return root, nil
}

// closeLinkRoot releases the checkout handle. With verify set, it first checks
// that the configured path still names the directory that was pinned.
func (s *scanner) closeLinkRoot(verify bool) (err error) {
	if s.linkRoot.root == nil {
		return nil
	}
	if verify {
		binding := s.options.linkBinding
		checked, pathErr := checkPinnedPath(s.linkRoot.logical, binding)
		err = pathErr
		if err == nil && !checked {
			info, infoErr := rootInfo(binding.physical)
			if infoErr != nil || !os.SameFile(info, binding.info) {
				err = failure(contract.CodeUnavailableRoot, infoErr)
			}
		}
	}
	err = errors.Join(err, s.linkRoot.root.Close())
	s.linkRoot = scanRoot{}
	return err
}

// visit records a directory that this resolution opened. After the resolution
// needs the link authority, every directory must belong to the checkout.
func (r *pathResolver) visit(cursor *directoryCursor) error {
	if len(r.visited) != 0 && r.visited[len(r.visited)-1].root == cursor.root {
		return nil
	}
	r.visited = append(r.visited, cursor)
	if !r.linked {
		return nil
	}
	return r.checkoutDirectory(cursor)
}

// useLinks switches the resolution to the link authority. A chain that was
// outside the checkout at any earlier step cannot use it.
func (r *pathResolver) useLinks() error {
	if r.linked {
		return nil
	}
	if _, err := r.scanner.openLinkRoot(); err != nil {
		return err
	}
	if journal := r.scanner.journal; journal != nil {
		// The journal does not watch the checks for nested checkouts.
		journal.invalidate()
	}
	r.linked = true
	for _, cursor := range r.visited {
		if err := r.checkoutDirectory(cursor); err != nil {
			return err
		}
	}
	return nil
}

// checkoutDirectory refuses a directory outside the pinned checkout, in an
// excluded root, or in another checkout nested below it. A nested checkout is
// recognized by its own .git entry, so one that Git does not list is refused too.
func (r *pathResolver) checkoutDirectory(cursor *directoryCursor) error {
	if r.checkout[cursor.physical] {
		return nil
	}
	checkout, err := r.scanner.openLinkRoot()
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(checkout.physical, cursor.physical)
	if err != nil || !filepath.IsLocal(relative) || containsGitDirectory(relative) || r.scanner.linksExclude(cursor.physical) {
		return failure(contract.CodePermissionDenied, nil)
	}
	if relative == "." {
		return nil
	}
	if err := r.unmarkedDirectory(cursor.root, "."); err != nil {
		return err
	}
	// A resolution can start below directories that it never opened.
	for parent := filepath.Dir(relative); parent != "."; parent = filepath.Dir(parent) {
		if r.checkout[filepath.Join(checkout.physical, parent)] {
			break
		}
		if err := r.unmarkedDirectory(checkout.root, parent); err != nil {
			return err
		}
	}
	if r.checkout == nil {
		r.checkout = make(map[string]bool)
	}
	r.checkout[cursor.physical] = true
	return nil
}

// unmarkedDirectory names a directory that had no .git entry. finish checks it
// again, because a new entry does not change the directory's identity.
type unmarkedDirectory struct {
	root *os.Root
	name string
}

func (r *pathResolver) unmarkedDirectory(root *os.Root, name string) error {
	if err := withoutGitEntry(root, name); err != nil {
		return err
	}
	r.unmarked = append(r.unmarked, unmarkedDirectory{root: root, name: name})
	return nil
}

func withoutGitEntry(root *os.Root, directory string) error {
	_, err := root.Lstat(filepath.Join(directory, ".git"))
	switch {
	case err == nil:
		return failure(contract.CodePermissionDenied, nil)
	case !errors.Is(err, os.ErrNotExist):
		return failure(contract.CodeUnavailableRoot, err)
	}
	return nil
}

func (s *scanner) linksExclude(path string) bool {
	return slices.ContainsFunc(s.options.excludedLinks, func(root string) bool { return Within(root, path) })
}

// linksRefuse reports whether a name is closed to links whether or not it
// exists: an excluded one, and the checkout's own .git entry.
func (s *scanner) linksRefuse(path string) bool {
	return strings.EqualFold(filepath.Base(path), ".git") || s.linksExclude(path)
}

// withoutGitIdentity refuses an entry that is the .git entry of its parent
// under a spelling that the filesystem folds into that name, or a hard link to it.
func withoutGitIdentity(parent *os.Root, info fs.FileInfo) error {
	if git, err := parent.Lstat(".git"); err == nil && os.SameFile(git, info) {
		return failure(contract.CodePermissionDenied, nil)
	}
	return nil
}

// walkLinkedFile records a linked file under its link name. It uses the entry
// that the resolver checked, so a replacement cannot redirect the read.
func (s *scanner) walkLinkedFile(location resolvedPath, logical string, forced bool) error {
	if !forced {
		if include, _ := s.selects(logical); !include {
			return nil
		}
	}
	return s.walkFile(location.parent, location.name, logical, location.physical, location.linked, false)
}

// LinkedFile returns the target of an inventoried link whose target lies
// outside the read roots. The link name is the only name that may be read.
func (s Snapshot) LinkedFile(path string) (target string, linked bool) {
	target = s.fileAliases.target(path)
	if target == "" || s.fileAliases.reads(target) {
		return "", false
	}
	return target, true
}

// SourceName resolves path to the name that the inventory uses for it, where
// canonical removes links and other spellings. A linked file has no other
// readable name, so it keeps its own name below its canonical parent directory.
func (s Snapshot) SourceName(path string, canonical func(string) (string, error)) (string, error) {
	if s.HasAliases {
		parent, err := canonical(filepath.Dir(path))
		if err != nil {
			return "", err
		}
		link := filepath.Join(parent, filepath.Base(path))
		if _, linked := s.LinkedFile(link); linked {
			return link, nil
		}
	}
	return canonical(path)
}

// LinkedTarget reports whether path is the target of a linked file outside the
// read roots. Such a file is readable under its link name and never editable.
func (s Snapshot) LinkedTarget(path string) bool {
	if s.fileAliases == nil || s.fileAliases.reads(path) {
		return false
	}
	for _, target := range s.fileAliases.targets {
		if target == path {
			return true
		}
	}
	return false
}

// reads reports whether a physical path lies in a pinned read root.
func (a *observedFileAliases) reads(physical string) bool {
	return slices.ContainsFunc(a.options.Roots, func(root string) bool {
		return Within(a.options.bindings[filepath.Clean(root)].physical, physical)
	})
}
