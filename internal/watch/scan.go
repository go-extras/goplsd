package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gitindex"
	"github.com/go-extras/goplsd/internal/safefs"
)

type scanRoot struct {
	root     *os.Root
	physical string
	logical  string
}

type scanScope struct {
	logical, physical string
	base              scanRoot
	name              string
}

type scanner struct {
	ctx             context.Context
	options         Options
	previous        map[string]Fingerprint
	previousAliases *observedFileAliases
	previousHidden  []string // Hidden directories that the previous scan listed.
	embedded        []string // Hidden directories listed for a //go:embed pattern.
	// equivalent permits digest reuse from a separately attested checkout.
	// The caller must prove that every selected regular file has the same
	// content as previous. The scan still enumerates the complete target tree,
	// checks its current metadata, and rereads files inside the young-file
	// window.
	equivalent       bool
	reusePath        contentReuseDomains
	reuseFS          map[uint64]bool
	filters          directoryFilters
	result           Snapshot
	scopes           []scanScope
	linkRoot         scanRoot // Opened when a link leaves the read roots.
	traversed        map[string]bool
	journal          *platformSnapshotJournal
	initial          *initialReads
	subtrees         *reuseManifest
	deferredSubtrees map[string]int
	deferredEntries  int
	bulk             bulkDirectoryProof
	cutoff           time.Time
	buffer           [32 << 10]byte
}

// Scan reads through checked directory handles and their relative descendants.
// Explicit configuration trees bypass filters, while mandatory exclusions and
// the original physical-root authorities remain in force in every pass.
func Scan(ctx context.Context, options Options) (_ Snapshot, resultErr error) {
	return scan(ctx, options, Snapshot{}, nil, reuseUnchangedSnapshot)
}

// ScanReuse avoids rereading regular-file content when the preceding complete
// hash is bound to the same non-restorable platform change identity. A missing
// or unsupported identity falls back to the ordinary content proof.
func ScanReuse(ctx context.Context, options Options, previous Snapshot) (_ Snapshot, resultErr error) {
	return untilUndisturbed(ctx, func() (Snapshot, error) {
		return scan(ctx, options, previous, nil, reuseUnchangedSnapshot)
	})
}

// maxDisturbedScans is the number of scans in a row that other programs can
// disturb.
const maxDisturbedScans = 5

// untilUndisturbed repeats a scan that has met a Go file at the moment when
// another program saved it. The next scan reads the new content.
func untilUndisturbed[T any](ctx context.Context, scan func() (T, error)) (T, error) {
	for disturbed := 1; ; disturbed++ {
		snapshot, err := scan()
		refusal, ok := errors.AsType[*contract.Error](err)
		if !ok || refusal.Data().Code != contract.CodeNotReady || ctx.Err() != nil || disturbed == maxDisturbedScans {
			return snapshot, err
		}
	}
}

// ScanIndexedCheckout verifies saved checkout inputs. On macOS, one changed
// Go source can be rehashed and checked against the entire existing manifest.
func ScanIndexedCheckout(ctx context.Context, options Options, previous Snapshot) (Snapshot, error) {
	return scan(ctx, options, previous, nil, reuseCheckoutSnapshot)
}

// scanEquivalentCheckout builds a target inventory from a content-equivalent
// sibling checkout without rereading stable regular-file bytes. It is an
// attach-only primitive: callers must fence it with an independent Git content
// equivalence proof before and after the scan. Ordinary request freshness must
// continue through ScanIndexedCheckout.
func scanEquivalentCheckout(ctx context.Context, options Options, previous Snapshot, fromRoot, toRoot string) (Snapshot, error) {
	if snapshot, supported, err := scanEquivalentNative(ctx, options, previous, fromRoot, toRoot, nil); supported || err != nil {
		return snapshot, err
	}
	rebased, ok := rebaseEquivalentSnapshot(previous, fromRoot, toRoot)
	if !ok {
		return Snapshot{}, failure(contract.CodeNotReady, nil)
	}
	return scanConfigured(ctx, options, rebased, nil, func(context.Context, Options, Snapshot) (Snapshot, bool, error) {
		return Snapshot{}, false, nil
	}, true)
}

// ScanGitEquivalentCheckout constructs a complete target inventory by
// borrowing content digests from an already observed sibling. The two ordinary
// Git index files must describe identical tracked content, every selected file
// must be tracked and stat-clean under the owner's size/mtime policy, and the
// platform verifier must prove exact target membership. Unsupported layouts
// return eligible=false so callers can use ScanIndexedCheckout.
func ScanGitEquivalentCheckout(ctx context.Context, options Options, previous Snapshot, fromRoot, toRoot, fromIndexPath, toIndexPath string) (Snapshot, bool, error) {
	if !equivalentNativeSupported() {
		return Snapshot{}, false, nil
	}
	fromIndex, err := gitindex.ReadSHA1(fromIndexPath)
	if err != nil {
		return Snapshot{}, false, nil
	}
	toIndex, err := gitindex.ReadSHA1(toIndexPath)
	if err != nil || fromIndex.Content != toIndex.Content || !snapshotMatchesIndex(previous, fromRoot, fromIndex) {
		return Snapshot{}, false, nil
	}
	snapshot, supported, err := scanEquivalentNative(ctx, options, previous, fromRoot, toRoot, &toIndex)
	if err != nil || !supported || !fromIndex.Current() || !toIndex.Current() {
		return Snapshot{}, false, err
	}
	return snapshot, true, nil
}

func snapshotMatchesIndex(snapshot Snapshot, root string, index gitindex.Index) bool {
	files := 0
	cutoff := time.Now().Add(-sourceModTimeCutoff)
	for path, fingerprint := range snapshot.Entries {
		if fingerprint.NotListed() {
			tracked, ok := trackedBelow(index, root, path)
			if !ok {
				return false
			}
			files += tracked
			continue
		}
		if !fingerprint.Mode.IsRegular() {
			continue
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(relative) {
			return false
		}
		entry, found := index.Find(filepath.ToSlash(relative))
		if !found || !entry.Matches(fingerprint.Size, fingerprint.Mode, fingerprint.Modified) || fingerprint.Modified.After(cutoff) {
			return false
		}
		files++
	}
	return files == len(index.Entries)
}

// trackedBelow counts the tracked files in a directory without a listing. Two
// checkouts with the same index leave out the same hidden directories, but a
// nested checkout exists in only one of them.
func trackedBelow(index gitindex.Index, root, directory string) (int, bool) {
	relative, err := filepath.Rel(root, directory)
	if err != nil || !filepath.IsLocal(relative) || !hiddenDirectory(directory) {
		return 0, false
	}
	prefix := filepath.ToSlash(relative) + "/"
	first, _ := slices.BinarySearchFunc(index.Entries, prefix, func(entry gitindex.Entry, path string) int {
		return strings.Compare(entry.Path, path)
	})
	count := 0
	for first+count < len(index.Entries) && strings.HasPrefix(index.Entries[first+count].Path, prefix) {
		count++
	}
	return count, true
}

type snapshotReuse func(context.Context, Options, Snapshot) (Snapshot, bool, error)

func scan(ctx context.Context, options Options, previous Snapshot, journal *platformSnapshotJournal, reuse snapshotReuse) (_ Snapshot, resultErr error) {
	return scanConfigured(ctx, options, previous, journal, reuse, false)
}

func scanConfigured(ctx context.Context, options Options, previous Snapshot, journal *platformSnapshotJournal, reuse snapshotReuse, equivalent bool) (_ Snapshot, resultErr error) {
	options, err := Pin(options)
	if err != nil {
		return Snapshot{}, err
	}
	var embedded []string // Hidden directories that the scan has listed.
	defer func() {
		if errors.Is(resultErr, errOverBudget) {
			resultErr = contract.NewInventoryBudgetError(contract.Identity{}, largestDirectories(ctx, options, embedded), resultErr)
		}
	}()
	// A retained plan only enumerates the inputs of its original scope. A
	// changed plan may also require full content where the old one used a header.
	if previous.reuseTree != nil && !options.SamePinnedScope(previous.reuseTree.scope) {
		previous = Snapshot{}
	}
	if journal == nil {
		if snapshot, reused, err := reuse(ctx, options, previous); err != nil {
			return Snapshot{}, err
		} else if reused {
			return snapshot, nil
		}
	}
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return Snapshot{}, err
	}
	s := &scanner{ctx: ctx, options: options, previous: previous.Entries, previousAliases: previous.fileAliases, previousHidden: previous.hidden,
		equivalent: equivalent, reusePath: newContentReuseDomains(), reuseFS: make(map[uint64]bool), filters: filters, journal: journal,
		cutoff: time.Now().Add(-sourceModTimeCutoff),
		result: Snapshot{Entries: make(map[string]Fingerprint), Roots: make(map[string]RootIdentity)}, traversed: make(map[string]bool)}
	if !equivalent && journal == nil && bulkSubtreeLayout(options, previous) && checkoutsStillNested(options, previous) {
		s.subtrees = previous.reuseTree
		// The first unfiltered deep traversal proves disjoint subtrees.
		// Later scopes can refer to an already proven entry. A proven
		// subtree holds no name that the filters exclude.
		if s.subtrees != nil && options.unfilteredProofs() && s.rootsShareDeepTraversal() {
			s.deferredSubtrees = make(map[string]int)
		}
		if s.subtrees != nil && previous.HasAliases && len(previous.Entries) >= 16384 {
			s.bulk.setDirectoryCursors(options.checkoutCursors)
			s.bulk.enableSubtreeWorkers()
		}
	}
	release, err := reserveScanRoots(ctx, options)
	if err != nil {
		return Snapshot{}, err
	}
	if release != nil {
		defer release()
	}
	roots := make(map[string]scanRoot, len(options.bindings))
	defer func() {
		for _, root := range roots {
			resultErr = errors.Join(resultErr, root.root.Close())
		}
		resultErr = errors.Join(resultErr, s.closeLinkRoot(false))
	}()
	shallowOnly := make(map[string]bool, len(options.ShallowRoots))
	for _, path := range options.ShallowRoots {
		shallowOnly[filepath.Clean(path)] = true
	}
	for _, path := range slices.Concat(options.Roots, options.IdentityRoots) {
		delete(shallowOnly, filepath.Clean(path))
	}
	for _, path := range slices.Concat(options.Files, options.GoCandidates) {
		delete(shallowOnly, options.configurationBases[filepath.Clean(path)])
	}
	for path, binding := range options.bindings {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, failure(contextCode(err), err)
		}
		checked, err := checkPinnedPath(path, binding)
		if err != nil {
			return Snapshot{}, err
		}
		// A shallow-only root is not an anchor for another scope. Its
		// captured incarnation lets us recognize it after closing the
		// handle, even if a replacement directory reuses the inode.
		if checked && shallowOnly[path] && binding.incarnation != "" {
			continue
		}
		base, err := openScanRoot(path, binding)
		if err != nil {
			return Snapshot{}, err
		}
		roots[path] = base
		s.result.HasAliases = s.result.HasAliases || path != binding.physical
		s.result.GoAliases = s.result.GoAliases || path != binding.physical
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
	// The first read root starts with an empty inventory. Join its
	// readers before a nested module, a disjoint root or an explicit
	// configuration file can revisit a path or spend the remaining budget.
	parallel := runtime.GOOS == "linux" && len(options.Roots) > 0 ||
		runtime.GOOS == "darwin" && len(options.Roots) == 1
	for index, scope := range s.scopes {
		if index == 0 && parallel && s.previous == nil && !equivalent {
			if err := s.walkInitialRoot(scope); err != nil {
				return Snapshot{}, err
			}
			continue
		}
		forced := index >= len(options.Roots)
		if forced && s.journal != nil {
			s.watchDirectoriesThrough(scope.base, filepath.Dir(scope.name))
		}
		if err := s.walkPath(scope.base.root, scope.name, scope.logical, scope.physical, nil, forced, 0, forced, false); err != nil {
			return Snapshot{}, err
		}
	}
	err = s.listEmbedded(previous)
	embedded = s.embedded
	if err != nil {
		return Snapshot{}, err
	}
	for _, path := range options.ShallowRoots {
		path = filepath.Clean(path)
		if err := s.scanShallowRoot(path, roots[path]); err != nil {
			return Snapshot{}, err
		}
	}
	providers, err := s.goProviders(roots)
	if err != nil {
		return Snapshot{}, err
	}
	// A renamed root still has a safe descriptor, but no longer denotes the
	// configured pathname. Refuse to publish its contents as a current snapshot.
	for path, binding := range options.bindings {
		checked, err := checkPinnedPath(path, binding)
		if err != nil {
			return Snapshot{}, err
		}
		if roots[path].root == nil {
			base, err := openScanRoot(path, binding)
			if err != nil {
				return Snapshot{}, err
			}
			if err := base.root.Close(); err != nil {
				return Snapshot{}, err
			}
			continue
		}
		if !checked {
			info, err := rootInfo(binding.physical)
			if err != nil || !os.SameFile(binding.info, info) {
				return Snapshot{}, failure(contract.CodeUnavailableRoot, err)
			}
		}
	}
	if err := s.closeLinkRoot(true); err != nil {
		return Snapshot{}, err
	}
	// With no provider contribution, a proof of the same entries and alias
	// bindings can retain the already computed revision and manifest.
	if s.subtrees != nil && previous.Revision != "" && len(options.GoCandidates) == 0 &&
		s.result.HasAliases == previous.HasAliases && s.result.GoAliases == previous.GoAliases &&
		maps.Equal(s.result.goLinks, previous.goLinks) && s.result.SameFileLinks(previous) &&
		s.sameObservedEntries(previous.Entries) {
		s.result.Entries, s.result.Revision, s.result.reuseTree = previous.Entries, previous.Revision, s.subtrees
		s.result.notListed, s.result.hidden = previous.notListed, previous.hidden
		return s.result, nil
	}
	s.materializeSubtrees()
	return s.finishInventory(providers)
}

// The revision and reuse plan must agree for a complete walk and an
// observation that has refreshed a single tracked file.
func (s *scanner) finishInventory(providers []string) (Snapshot, error) {
	paths := make([]string, 0, len(s.result.Entries))
	for path := range s.result.Entries {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	hash := sha256.New()
	if s.result.HasAliases {
		if _, err := io.WriteString(hash, "aliases\n"); err != nil {
			return Snapshot{}, failure(contract.CodeBackendFailure, err)
		}
	}
	record := s.buffer[:0]
	for _, path := range providers {
		record = strconv.AppendQuote(append(record[:0], "go-provider:"...), path)
		_, _ = hash.Write(append(record, '\n'))
	}
	for _, path := range paths {
		if target, linked := s.result.goLinks[path]; linked && target != "" {
			record = strconv.AppendQuote(append(record[:0], "directory-link:"...), path)
			record = strconv.AppendQuote(append(record, ':'), target)
			_, _ = hash.Write(append(record, '\n'))
		}
		if target := s.result.fileAliases.target(path); target != "" {
			record = strconv.AppendQuote(append(record[:0], "alias:"...), path)
			record = strconv.AppendQuote(append(record, ':'), target)
			_, _ = hash.Write(append(record, '\n'))
		}
		record = appendFingerprint(record[:0], path, s.result.Entries[path])
		if _, err := hash.Write(record); err != nil {
			return Snapshot{}, failure(contract.CodeBackendFailure, err)
		}
	}
	s.result.Revision = hex.EncodeToString(hash.Sum(nil))
	s.result.notListed, s.result.hidden = hiddenAndNotListed(s.result.Entries, paths)
	s.options.restartShallowSeed = nil
	s.result.reuseTree = buildReuseManifest(s.options, s.result, paths)
	return s.result, nil
}

func openScanRoot(path string, binding rootBinding) (scanRoot, error) {
	root, err := safefs.OpenRoot(binding.physical)
	if err != nil {
		return scanRoot{}, failure(contract.CodeUnavailableRoot, err)
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(binding.info, info) {
		return scanRoot{}, failure(contract.CodeUnavailableRoot, errors.Join(err, root.Close()))
	}
	if binding.incarnation != "" {
		observed, err := directoryIdentity(root, info)
		if err != nil || observed != binding.incarnation || !shallowDirectoryFilesystem(root) {
			return scanRoot{}, failure(contract.CodeUnavailableRoot, errors.Join(err, root.Close()))
		}
	}
	return scanRoot{root: root, physical: binding.physical, logical: path}, nil
}

func (s *scanner) scanShallowRoot(path string, base scanRoot) (resultErr error) {
	if err := s.ctx.Err(); err != nil {
		return failure(contextCode(err), err)
	}
	binding := s.options.bindings[path]
	if base.root == nil {
		var err error
		base, err = openScanRoot(path, binding)
		if err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, base.root.Close()) }()
	}
	s.result.Roots[path] = RootIdentity{Physical: base.physical, Info: binding.info}
	return readDirectory(base.root, func(name string) error {
		if err := s.ctx.Err(); err != nil {
			return failure(contextCode(err), err)
		}
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			return nil
		}
		logical := filepath.Join(path, name)
		return s.walkPath(base.root, name, logical, filepath.Join(base.physical, name), nil, true, 0, false, true)
	})
}

// checkPinnedPath verifies the spelling of the root and reports whether the
// same operation also verified its identity.
func checkPinnedPath(path string, binding rootBinding) (bool, error) {
	if path == binding.physical {
		if same, checked := sameDirectRoot(path, binding.info); checked {
			if !same {
				return false, failure(contract.CodeUnavailableRoot, nil)
			}
			return true, nil
		}
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != binding.physical {
		return false, failure(contract.CodeUnavailableRoot, err)
	}
	return false, nil
}

// Keep the revision preimage byte-for-byte compatible with the existing
// length-prefixed path, lowercase digest, and decimal metadata encoding.
func appendFingerprint(record []byte, path string, entry Fingerprint) []byte {
	record = strconv.AppendInt(record, int64(len(path)), 10)
	record = append(record, ':')
	record = append(record, path...)
	record = append(record, ':')
	size, modified := entry.Size, entry.Modified.UnixNano()
	if entry.HeaderBytes > 0 {
		record = append(record, 'h')
		size, modified = int64(entry.HeaderBytes), 0
	}
	record = hex.AppendEncode(record, entry.Digest[:])
	record = strconv.AppendInt(append(record, ':'), size, 10)
	record = strconv.AppendUint(append(record, ':'), uint64(entry.Mode), 10)
	record = strconv.AppendInt(append(record, ':'), modified, 10)
	record = append(record, ':')
	record = append(record, entry.DirectoryIdentity...)
	return append(record, '\n')
}

func (s *scanner) add(path string, fingerprint Fingerprint) error {
	if s.inDeferredSubtree(path) {
		// Preserve normal map replacement semantics if a second selection
		// needs to record a path already covered by a deferred proof.
		s.materializeSubtrees()
	}
	if _, exists := s.result.Entries[path]; !exists && s.observedEntryCount() >= s.options.MaxFiles {
		return budgetFailure(nil)
	}
	s.result.Entries[path] = fingerprint
	return nil
}

// reuseBulkSubtree verifies a fully selected directory through the live
// parent. Changed membership or metadata returns to the ordinary scan.
func (s *scanner) reuseBulkSubtree(parent *os.Root, name, logical string, info fs.FileInfo, ancestors []fs.FileInfo) (bool, error) {
	index, found := s.bulkSubtreeIndex(logical)
	if !found || s.previous[logical].Mode != info.Mode() {
		return false, nil
	}
	for _, ancestor := range ancestors {
		if os.SameFile(ancestor, info) {
			return false, nil
		}
	}
	if !s.verifyBulkSubtree(parent, name, info, index, &s.bulk) {
		return false, nil
	}
	return true, s.retainVerifiedSubtree(index)
}

func (s *scanner) bulkSubtreeIndex(logical string) (int, bool) {
	index, found := slices.BinarySearchFunc(s.subtrees.nodes, logical, func(node reuseManifestNode, path string) int {
		return strings.Compare(node.path, path)
	})
	// The walk has to decide again whether it lists a hidden directory, because
	// the source that embeds it can be outside the subtree.
	return index, found && !s.subtrees.nodes[index].alias && s.previous[logical].Mode.IsDir() &&
		!slices.ContainsFunc(s.previousHidden, func(directory string) bool { return Within(logical, directory) })
}

func (s *scanner) verifyBulkSubtree(parent *os.Root, name string, info fs.FileInfo, index int, worker *bulkDirectoryProof) bool {
	stream, opened := worker.openVerifiedDeepChild(s.ctx, parent, name, info.Mode(), s.subtrees, s.previous, index, s.cutoff)
	if stream == nil {
		return false
	}
	binding := reuseParentCache{}
	valid := os.SameFile(info, opened) && binding.validateChildBinding(parent, name, opened)
	return stream.Close() == nil && valid
}

func (s *scanner) retainVerifiedSubtree(index int) error {
	node := s.subtrees.nodes[index]
	if s.deferredSubtrees != nil {
		if s.inDeferredSubtree(node.path) {
			return nil
		}
		if int(node.subtreeSize) > s.options.MaxFiles-s.observedEntryCount() ||
			node.subtreeBytes > s.options.MaxBytes-s.result.Bytes {
			return budgetFailure(nil)
		}
		s.deferredSubtrees[node.path] = index
		s.deferredEntries += int(node.subtreeSize)
		s.result.Bytes += node.subtreeBytes
		s.result.ReusedBytes += node.subtreeBytes
		return nil
	}
	entry := s.previous[node.path]
	_, seen := s.result.Entries[node.path]
	if err := s.add(node.path, entry); err != nil {
		return err
	}
	if entry.Mode.IsDir() {
		if !entry.NotListed() {
			s.traversed[node.path] = false
		}
		for child := node.firstChild; child >= 0; child = s.subtrees.nodes[child].nextSibling {
			if err := s.retainVerifiedSubtree(int(child)); err != nil {
				return err
			}
		}
	} else if !seen {
		size := entry.chargedBytes()
		if size > s.options.MaxBytes-s.result.Bytes {
			return budgetFailure(nil)
		}
		s.result.Bytes += size
		s.result.ReusedBytes += size
	}
	return nil
}

// rootsShareDeepTraversal allows the full checkout and its ordinary
// nested module roots to share the same inventory entries. Their pinned
// directory bindings still have to pass the normal before and after checks.
func (s *scanner) rootsShareDeepTraversal() bool {
	if len(s.options.Roots) == 0 || len(s.options.ShallowRoots) != 0 {
		return false
	}
	root := filepath.Clean(s.options.Roots[0])
	physical := s.options.bindings[root].physical
	for _, path := range s.options.Roots[1:] {
		path = filepath.Clean(path)
		relative, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(relative) ||
			filepath.Join(physical, relative) != s.options.bindings[path].physical {
			return false
		}
	}
	return true
}

func (s *scanner) observedEntryCount() int { return len(s.result.Entries) + s.deferredEntries }

func (s *scanner) inDeferredSubtree(path string) bool {
	if len(s.deferredSubtrees) == 0 {
		return false
	}
	if _, exists := s.previous[path]; !exists {
		return false
	}
	for root := range s.deferredSubtrees {
		if path == root || len(path) > len(root) && path[len(root)] == os.PathSeparator && strings.HasPrefix(path, root) {
			return true
		}
	}
	return false
}

func (s *scanner) sameObservedEntries(previous map[string]Fingerprint) bool {
	if s.deferredEntries == 0 {
		return maps.Equal(s.result.Entries, previous)
	}
	if s.observedEntryCount() != len(previous) {
		return false
	}
	for path, entry := range s.result.Entries {
		if prior, ok := previous[path]; !ok || prior != entry {
			return false
		}
	}
	return true
}

func (s *scanner) materializeSubtrees() {
	for _, index := range s.deferredSubtrees {
		s.copyDeferredSubtree(index)
	}
	s.deferredSubtrees = nil
	s.deferredEntries = 0
}

func (s *scanner) copyDeferredSubtree(index int) {
	node := s.subtrees.nodes[index]
	entry := s.previous[node.path]
	s.result.Entries[node.path] = entry
	if entry.Mode.IsDir() && !entry.NotListed() {
		s.traversed[node.path] = false
	}
	for child := node.firstChild; child >= 0; child = s.subtrees.nodes[child].nextSibling {
		s.copyDeferredSubtree(int(child))
	}
}

func (s *scanner) walk(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int) error {
	return s.walkPath(parent, name, logical, physical, ancestors, forced, links, false, false)
}

func (s *scanner) walkPath(parent *os.Root, name, logical, physical string, ancestors []fs.FileInfo, forced bool, links int, missingRoot, shallow bool) (resultErr error) {
	if err := s.ctx.Err(); err != nil {
		return failure(contextCode(err), err)
	}
	if excludedRoot(s.options, logical) || excludedRoot(s.options, physical) {
		return nil
	}
	include, descend := s.selects(logical)
	if forced {
		include, descend = true, true
	}
	if !include && !descend {
		return nil // A fully pruned link need not resolve or grant target authority.
	}
	// Without selection filters, an explicit scope sees exactly the entries
	// that a previous deep walk already verified.
	if wasForced, visited := s.traversed[logical]; visited && (!forced || wasForced || len(s.filters.ordered) == 0) {
		return nil
	}
	if s.previous[logical].Mode.IsDir() && s.inDeferredSubtree(logical) {
		return nil
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		return s.walkResolved(parent, name, logical, physical, ancestors, forced, links, missingRoot)
	}
	info, err := parent.Lstat(name)
	if err != nil {
		if len(ancestors) != 0 && !GoInputName(name) && vanished(err) {
			return nil // Often a temporary file.
		}
		if errors.Is(err, os.ErrNotExist) {
			if missingRoot {
				return nil
			}
			if len(ancestors) != 0 {
				// An enumerated child disappeared before its stat. A fresh
				// walk may observe a complete snapshot of the same root.
				return failure(contract.CodeNotReady, err)
			}
		}
		return failure(contract.CodeUnavailableRoot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return s.walkResolved(parent, name, logical, physical, ancestors, forced, links, missingRoot)
	}
	if !info.IsDir() && !include {
		return nil
	}
	if info.IsDir() {
		if shallow {
			return nil
		}
		// A scope root has no ancestors. It is always listed.
		mayLeaveOut := include && !forced && len(ancestors) != 0
		if mayLeaveOut && hiddenDirectory(logical) && !s.namedByFilter(logical) {
			return s.addNotListed(logical, info)
		}
		if s.subtrees != nil && include && !forced && links == 0 && logical == physical {
			reused, err := s.reuseBulkSubtree(parent, name, logical, info, ancestors)
			if reused || err != nil {
				return err
			}
		}
		directory, opened, err := safefs.OpenDirectory(parent, name)
		if err != nil {
			if len(ancestors) != 0 && errors.Is(err, os.ErrNotExist) {
				return failure(contract.CodeNotReady, err)
			}
			return failure(contract.CodeUnavailableRoot, err)
		}
		defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
		if !os.SameFile(info, opened) {
			return failure(contract.CodeNotReady, nil)
		}
		if mayLeaveOut {
			nested, err := s.leaveCheckoutOut(directory, info, logical, physical)
			if nested || err != nil {
				return err
			}
		}
		if s.journal != nil {
			s.journal.watchOpenedDirectory(physical, opened)
		}
		for _, ancestor := range ancestors {
			if os.SameFile(ancestor, opened) {
				return failure(contract.CodeInvalidConfiguration, nil)
			}
		}
		if include {
			if s.initial != nil {
				if err := s.initial.reserve(0); err != nil {
					return err
				}
			}
			identity, err := directoryIdentity(directory, opened)
			if err != nil {
				return failure(contract.CodeUnavailableRoot, err)
			}
			reuseIdentity, _ := s.contentReuseIdentity(physical, opened)
			if err := s.add(logical, Fingerprint{Mode: opened.Mode(), DirectoryIdentity: identity,
				ReuseIdentity: reuseIdentity}); err != nil {
				return err
			}
		}
		walked, walkErr := s.walkBulkRoot(directory, opened, logical, physical, ancestors, forced)
		switch {
		case walked:
			err = walkErr
		case s.initial != nil:
			err = s.readInitialDirectory(directory, logical, physical, append(ancestors, opened))
		default:
			err = readDirectory(directory, func(child string) error {
				if child == ".git" {
					return nil
				}
				return s.walk(directory, child, filepath.Join(logical, child), filepath.Join(physical, child), append(ancestors, opened), forced, 0)
			})
		}
		if err != nil {
			return err
		}
		if err := unchangedEntry(parent, name, opened); err != nil {
			return err
		}
		s.traversed[logical] = forced
		return nil
	}
	return s.walkFile(parent, name, logical, physical, info, shallow)
}

// selects applies the directory filters to a logical path.
func (s *scanner) selects(logical string) (include, descend bool) {
	return s.filters.selects(s.options, logical)
}

// walkFile records the regular file that the caller has just observed.
func (s *scanner) walkFile(parent *os.Root, name, logical, physical string, info fs.FileInfo, shallow bool) error {
	err := s.observeFile(parent, name, logical, physical, info, shallow)
	failure, failed := errors.AsType[*contract.Error](err)
	if !failed || s.ctx.Err() != nil || shallow || GoInputName(filepath.Base(logical)) ||
		failure.Data().Code != contract.CodeNotReady && failure.Data().Code != contract.CodeUnavailableRoot {
		return err
	}
	// A program can write a log or a database without a pause, or keep others
	// from reading it. Such a file must not make the scan fail, because no
	// answer comes from its content.
	current, statErr := parent.Lstat(name)
	switch {
	case vanished(statErr) && s.result.fileAliases.target(logical) == "":
		return nil
	case statErr != nil || !current.Mode().IsRegular():
		return err
	}
	return s.addNotRead(parent, name, logical, physical, current)
}

// vanished reports whether a listed file is gone. On Windows, the name of a
// deleted file stays until its last handle is closed, and denies access.
func vanished(err error) bool {
	return errors.Is(err, os.ErrNotExist) || runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission)
}

func (s *scanner) observeFile(parent *os.Root, name, logical, physical string, info fs.FileInfo, shallow bool) error {
	if _, exists := s.result.Entries[logical]; exists || s.inDeferredSubtree(logical) {
		return nil
	}
	if !info.Mode().IsRegular() {
		return failure(contract.CodePermissionDenied, nil)
	}
	if s.observedEntryCount() >= s.options.MaxFiles {
		return budgetFailure(nil)
	}
	// Shallow roots enumerate files relative to their own pinned base.
	// A link resolved below any root returns through the non-shallow walk.
	if logical != physical && !shallow {
		s.recordFileAlias(logical, physical)
		s.result.GoAliases = s.result.GoAliases || GoInputName(filepath.Base(logical))
	}
	if shallow && s.options.restartShallowSeed != nil {
		if previous, ok := s.proveRestartShallowFile(parent, name, logical, physical, info); ok {
			return s.addReusedFile(logical, previous)
		}
	}
	if previous, ok := s.reuse(logical, physical, info, shallow); ok {
		after, err := parent.Lstat(name)
		if err == nil && os.SameFile(info, after) &&
			info.Mode() == after.Mode() && info.Size() == after.Size() && info.ModTime().Equal(after.ModTime()) {
			if err := s.watchFile(parent, name, logical, physical, info, after, previous); err != nil {
				return err
			}
			return s.addReusedFile(logical, previous)
		}
	}
	if !shallow && irrelevantContent(filepath.Base(logical), info.Size()) {
		if s.initial != nil {
			if err := s.initial.reserve(0); err != nil {
				return err
			}
		}
		return s.addNotRead(parent, name, logical, physical, info)
	}
	budget := s.options.MaxBytes - s.result.Bytes
	if s.initial != nil {
		if err := s.initial.reserve(info.Size()); err != nil {
			return err
		}
		budget = info.Size()
	}
	beforeIdentity, _ := s.contentReuseIdentity(physical, info)
	var digest [sha256.Size]byte
	var after fs.FileInfo
	var headerBytes int
	var err error
	headerLimit := 0
	if shallow {
		headerLimit = s.options.goHeaderLimit(logical)
	}
	if headerLimit == 0 && s.journal != nil && info.Size() <= budget {
		if file, after, read := s.journal.readFile(s.ctx, parent, name, physical, info, beforeIdentity, s.buffer[:]); read {
			return s.recordHashedFile(logical, physical, after, file)
		}
	}
	if headerLimit == 0 {
		digest, after, err = safefs.HashObservedFile(s.ctx, parent, name, info, budget, s.buffer[:])
	} else {
		var selectPrefix func([]byte) int
		if headerLimit < 0 {
			headerLimit, selectPrefix = goHeaderProbeSize, goHeaderLength
		}
		digest, after, headerBytes, err = safefs.HashObservedPrefix(s.ctx, parent, name, info, budget, s.buffer[:headerLimit], s.buffer[:], selectPrefix)
	}
	if err != nil {
		code := contract.CodeUnavailableRoot
		switch {
		case s.initial != nil && errors.Is(err, safefs.ErrTooLarge):
			// The observed size fit the shared budget. The file grew
			// between the reservation and the checked read.
			return failure(contract.CodeNotReady, safefs.ErrChanged)
		case errors.Is(err, safefs.ErrTooLarge):
			return budgetFailure(err)
		case errors.Is(err, safefs.ErrNotRegular):
			code = contract.CodePermissionDenied
		case errors.Is(err, safefs.ErrChanged), errors.Is(err, os.ErrNotExist):
			code = contract.CodeNotReady
		case s.ctx.Err() != nil:
			code = contextCode(s.ctx.Err())
		}
		return failure(code, err)
	}
	if s.initial != nil && after.Size() != info.Size() {
		return failure(contract.CodeNotReady, safefs.ErrChanged)
	}
	if err := s.recordHashedFile(logical, physical, after, Fingerprint{
		Digest: digest, ReuseIdentity: beforeIdentity, Size: after.Size(), Mode: after.Mode(), Modified: after.ModTime(), HeaderBytes: headerBytes,
	}); err != nil {
		return err
	}
	return s.watchFile(parent, name, logical, physical, info, after, s.result.Entries[logical])
}

// watchFile adds an observed file to the journal. If the file has changed
// again, the journal gives up. The scan goes on unless it is a Go input.
func (s *scanner) watchFile(parent *os.Root, name, logical, physical string, observed, expected fs.FileInfo, file Fingerprint) error {
	if s.journal == nil {
		return nil
	}
	err := s.journal.watchFile(s.ctx, parent, name, physical, observed, expected, file, s.buffer[:])
	if err != nil && s.ctx.Err() == nil && !GoInputName(filepath.Base(logical)) {
		return nil
	}
	return err
}

// Bind the digest to the generation observed before hashing. A same-inode
// writer can preserve size and mtime while the descriptor is being verified.
func (s *scanner) recordHashedFile(logical, physical string, after fs.FileInfo, file Fingerprint) error {
	if file.ReuseIdentity != ([reuseIdentitySize]byte{}) {
		identity, supported := s.contentReuseIdentity(physical, after)
		if supported && identity != file.ReuseIdentity {
			return failure(contract.CodeNotReady, safefs.ErrChanged)
		}
		if !supported {
			file.ReuseIdentity = [reuseIdentitySize]byte{}
		}
	}
	if err := s.add(logical, file); err != nil {
		return err
	}
	s.result.Bytes += file.Size
	hashed := file.Size
	if file.HeaderBytes > 0 {
		hashed = int64(file.HeaderBytes)
	}
	s.result.HashedBytes += hashed
	return nil
}

func (s *scanner) reuse(path, physical string, current fs.FileInfo, shallow bool) (Fingerprint, bool) {
	previous, ok := s.previous[path]
	if !ok || previous.Size != current.Size() || previous.Mode != current.Mode() ||
		s.previousAliases.target(path) != s.result.fileAliases.target(path) {
		return Fingerprint{}, false
	}
	if !s.equivalent && !previous.Modified.Equal(current.ModTime()) {
		return Fingerprint{}, false
	}
	if current.ModTime().After(s.cutoff) {
		return Fingerprint{}, false
	}
	limit := 0
	if shallow {
		limit = s.options.goHeaderLimit(path)
	}
	// Discovery must establish the boundary for the current plan. A cached
	// full digest or a previously fixed prefix does not establish that boundary.
	if limit < 0 || previous.HeaderBytes != limit {
		return Fingerprint{}, false
	}
	if s.equivalent {
		previous.Modified = current.ModTime()
		previous.ReuseIdentity, _ = s.contentReuseIdentity(physical, current)
	}
	return previous, true
}

func rebaseEquivalentSnapshot(previous Snapshot, fromRoot, toRoot string) (Snapshot, bool) {
	fromRoot, toRoot = filepath.Clean(fromRoot), filepath.Clean(toRoot)
	if !filepath.IsAbs(fromRoot) || !filepath.IsAbs(toRoot) || fromRoot == toRoot || len(previous.Entries) == 0 {
		return Snapshot{}, false
	}
	entries := make(map[string]Fingerprint, len(previous.Entries))
	for path, fingerprint := range previous.Entries {
		relative, err := filepath.Rel(fromRoot, path)
		if err != nil || !filepath.IsLocal(relative) {
			return Snapshot{}, false
		}
		target := filepath.Join(toRoot, relative)
		if fingerprint.NotListed() {
			// Untracked directories such as .claude or .idea are often in
			// only one of the checkouts. The scan of the target finds a
			// directory that this check misses.
			if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		if _, exists := entries[target]; exists {
			return Snapshot{}, false
		}
		entries[target] = fingerprint
	}
	return Snapshot{Entries: entries, Bytes: previous.Bytes}, true
}

func (s *scanner) contentReuseIdentity(path string, info fs.FileInfo) ([reuseIdentitySize]byte, bool) {
	domain, ok := s.reusePath.lookup(path)
	if !ok {
		return [reuseIdentitySize]byte{}, false
	}
	if s.reuseFS == nil {
		s.reuseFS = make(map[uint64]bool)
	}
	supported, known := s.reuseFS[domain]
	if !known {
		supported = contentReuseFilesystem(path)
		s.reuseFS[domain] = supported
	}
	if !supported {
		return [reuseIdentitySize]byte{}, false
	}
	return contentReuseIdentity(path, info)
}

func unchangedEntry(parent *os.Root, name string, expected fs.FileInfo) error {
	after, err := parent.Lstat(name)
	if err != nil || !os.SameFile(expected, after) || expected.Mode() != after.Mode() {
		return failure(contract.CodeNotReady, err)
	}
	return nil
}

// Read names through the directory handle. The walk checks metadata once it
// knows which names matter. Rooted ReadDir on Unix already stats every entry.
func readDirectory(root *os.Root, visit func(string) error) (err error) {
	directory, err := root.Open(".")
	if err != nil {
		return failure(contract.CodeUnavailableRoot, err)
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	for {
		names, readErr := directory.Readdirnames(128)
		for _, name := range names {
			if err := visit(name); err != nil {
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
