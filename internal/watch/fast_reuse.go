package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	minimumParallelReuseEntries = 256
	maximumParallelReuseWorkers = 4
	checkoutSubtreeWork         = 16
	maximumCachedReuseRoots     = 32
	sourceModTimeCutoff         = 2 * time.Second
)

type reuseManifest struct {
	scope        Options // Pin owns the maps and slices for this immutable observation.
	filters      directoryFilters
	subtrees     bool
	headersReady bool // Every file digest covers exactly the bytes required by scope.
	nodes        []reuseManifestNode
	directories  int
	children     []int32
	roots        []int
	bulkShallow  map[string]int
	shallow      []reuseShallowRoot
	hashedBytes  int64
	reusedBytes  int64
	newestFile   time.Time // Upper bound on file mtimes, used only to schedule the walk.
}

type reuseManifestNode struct {
	path         string
	base         string
	alias        bool
	notListed    bool
	nameOffset   int32
	directory    int32 // Dense directory index, or -1 for a regular file.
	childStart   int32
	firstChild   int32
	nextSibling  int32
	childCount   int32
	subtreeSize  int32
	subtreeBytes int64
}

type reuseShallowRoot struct {
	path       string
	children   []string
	membership shallowDirectoryState
	bulkFiles  []int
	bulkID     [sha256.Size]byte
}

// A reuse attempt owns changes to its shallow evidence. A failed attempt
// leaves the published manifest and its evidence untouched.
type shallowReuse struct {
	roots   []reuseShallowRoot
	changed bool
}

// PrepareReuse attaches an in-memory validation plan to a restored immutable
// snapshot. Invalid or unsupported plans simply preserve the full-scan path.
func PrepareReuse(options Options, snapshot Snapshot) Snapshot {
	options, err := Pin(options)
	if err != nil {
		return snapshot
	}
	paths := slices.Sorted(maps.Keys(snapshot.Entries))
	snapshot.reuseTree = buildReuseManifest(options, snapshot, paths)
	snapshot.notListed, snapshot.hidden = hiddenAndNotListed(snapshot.Entries, paths)
	return snapshot
}

// buildReuseManifest retains only tree links and existing path strings. The
// fingerprints remain canonical in Snapshot.Entries, so an unchanged
// generation does not duplicate content identities or semantic input hashes.
func buildReuseManifest(options Options, snapshot Snapshot, paths []string) *reuseManifest {
	if (!parallelReuseLayout(options, snapshot) && !bulkSubtreeLayout(options, snapshot)) ||
		len(paths) < minimumParallelReuseEntries || len(paths) > math.MaxInt32 {
		return nil
	}
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return nil
	}
	manifest := &reuseManifest{scope: options, filters: filters, subtrees: !parallelReuseLayout(options, snapshot),
		headersReady: true, nodes: make([]reuseManifestNode, len(paths))}
	indexByPath := make(map[string]int, len(paths))
	lastChild := make([]int32, len(paths))
	for index := range lastChild {
		lastChild[index] = -1
	}
	for index, path := range paths {
		entry := snapshot.Entries[path]
		base := reuseBase(options, path)
		if base == "" {
			return nil
		}
		name := filepath.Base(path)
		_, linked := snapshot.goLinks[path]
		manifest.nodes[index] = reuseManifestNode{path: path, base: base, directory: -1, alias: linked || snapshot.fileAliases.target(path) != "",
			notListed:  entry.NotListed(),
			nameOffset: int32(len(path) - len(name)), childStart: -1, firstChild: -1, nextSibling: -1} // #nosec G115 -- path length is bounded by the platform.
		indexByPath[path] = index
		if entry.Mode.IsDir() {
			manifest.nodes[index].directory = int32(manifest.directories) // #nosec G115 -- the directory count is bounded by len(paths).
			manifest.directories++
		}
		if !entry.Mode.IsDir() {
			if !entry.Mode.IsRegular() {
				return nil
			}
			if entry.Modified.After(manifest.newestFile) {
				manifest.newestFile = entry.Modified
			}
			if manifest.headersReady && (options.goHeaders != nil || entry.HeaderBytes != 0) {
				limit := options.compactGoHeaderLimit(path, snapshot.Entries)
				manifest.headersReady = limit >= 0 && limit == entry.HeaderBytes
			}
			validated := entry.chargedBytes()
			if entry.HeaderBytes > 0 {
				validated = int64(entry.HeaderBytes)
			}
			if entry.ReuseIdentity == ([reuseIdentitySize]byte{}) {
				manifest.hashedBytes += validated
			} else {
				manifest.reusedBytes += validated
			}
		}
	}
	for index, path := range paths {
		parentIndex, ok := indexByPath[filepath.Dir(path)]
		if index == 0 || !ok || !snapshot.Entries[paths[parentIndex]].Mode.IsDir() {
			manifest.roots = append(manifest.roots, index)
			continue
		}
		if manifest.nodes[parentIndex].notListed {
			// A read root inside this directory is part of the snapshot, so
			// the entry alone does not decide how to check what is below it.
			return nil
		}
		if manifest.nodes[parentIndex].firstChild < 0 {
			manifest.nodes[parentIndex].firstChild = int32(index) // #nosec G115 -- len(paths) was bounded by MaxInt32.
		} else {
			manifest.nodes[lastChild[parentIndex]].nextSibling = int32(index) // #nosec G115 -- len(paths) was bounded by MaxInt32.
		}
		lastChild[parentIndex] = int32(index) // #nosec G115 -- len(paths) was bounded by MaxInt32.
		manifest.nodes[parentIndex].childCount++
	}
	for index := len(manifest.nodes) - 1; index >= 0; index-- {
		size := int32(1)
		var bytes int64
		if entry := snapshot.Entries[manifest.nodes[index].path]; entry.Mode.IsRegular() {
			bytes = entry.chargedBytes()
			if bytes < 0 || bytes > options.MaxBytes {
				return nil
			}
		}
		for child := manifest.nodes[index].firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
			size += manifest.nodes[child].subtreeSize
			if manifest.nodes[child].subtreeBytes > options.MaxBytes-bytes {
				return nil
			}
			bytes += manifest.nodes[child].subtreeBytes
			manifest.nodes[index].alias = manifest.nodes[index].alias || manifest.nodes[child].alias
		}
		manifest.nodes[index].subtreeSize = size
		manifest.nodes[index].subtreeBytes = bytes
	}
	manifest.children = make([]int32, 0, len(manifest.nodes)-len(manifest.roots))
	for index := range manifest.nodes {
		node := &manifest.nodes[index]
		if node.childCount == 0 {
			continue
		}
		node.childStart = int32(len(manifest.children)) // #nosec G115 -- len(nodes) was bounded by MaxInt32.
		for child := node.firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
			manifest.children = append(manifest.children, child)
		}
	}
	shallowByPath := make(map[string]int, len(options.ShallowRoots))
	for _, path := range options.ShallowRoots {
		path = filepath.Clean(path)
		shallowByPath[path] = len(manifest.shallow)
		manifest.shallow = append(manifest.shallow, reuseShallowRoot{path: path})
	}
	for _, node := range manifest.nodes {
		if index, ok := shallowByPath[filepath.Dir(node.path)]; ok {
			manifest.shallow[index].children = append(manifest.shallow[index].children, filepath.Base(node.path))
		}
	}
	for index := range manifest.shallow {
		slices.Sort(manifest.shallow[index].children)
	}
	return manifest
}

// skips reports whether the ordinary walk passes over a name in a listed
// directory: an installed node_modules that a filter excludes, or an excluded
// worktree. A proof asks this only about names without an entry, so a tree with
// such directories is as cheap to prove as one without them.
func (tree *reuseManifest) skips(directory int, name string) bool {
	path := filepath.Join(tree.nodes[directory].path, name)
	if excludedRoot(tree.scope, path) {
		return true
	}
	include, descend := tree.filters.selects(tree.scope, path)
	return !include && !descend
}

// skippable limits the names in one directory for which skips can hold.
func (tree *reuseManifest) skippable() int {
	return len(tree.filters.ordered) + len(tree.scope.ExcludedRoots) + len(tree.scope.excludedPhysical)
}

func parallelReuseLayout(options Options, snapshot Snapshot) bool {
	return parallelReuseSupported() && !snapshot.HasAliases && options.unfilteredProofs()
}

// The scanner can prove unchanged subtrees alongside aliases in an unfiltered
// checkout, or one whose filters only exclude names. A literal allowlist also
// permits subtree proofs, with ordinary traversal of the prefixes leading to
// the included paths.
func bulkSubtreeLayout(options Options, snapshot Snapshot) bool {
	if runtime.GOOS == "linux" {
		// A literal exclusion such as node_modules is safe here, because
		// the proof skips that name. Keep shallow scopes and complex
		// filters out.
		return snapshot.HasAliases && options.unfilteredProofs() &&
			len(options.ShallowRoots) == 0 && len(options.GoCandidates) == 0 && options.goHeaders == nil
	}
	if !supportsShallowBulk {
		return false
	}
	if options.unfilteredProofs() {
		return snapshot.HasAliases
	}
	if len(options.Filters) < 2 || options.Filters[0] != "-" {
		return false
	}
	for _, filter := range options.Filters[1:] {
		if !strings.HasPrefix(filter, "+") || len(filter) < 2 || strings.ContainsAny(filter[1:], "*?[]{}\\") ||
			!filepath.IsLocal(filter[1:]) || filepath.Clean(filter[1:]) != filter[1:] || filter[1:] == "." {
			return false
		}
	}
	return true
}

func reuseBase(options Options, path string) string {
	for {
		if _, ok := options.bindings[path]; ok {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return ""
		}
		path = parent
	}
}

// reuseUnchangedSnapshot proves a previous forest in parallel. It avoids the
// serial descriptor walk by checking safe change identities and hashing the
// remaining files concurrently. Deep directories must keep their exact names,
// shallow roots must gain no relevant files, and Go-provider presence remains
// part of the same revision.
func reuseUnchangedSnapshot(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	return reuseSnapshot(ctx, options, previous, 0, nil)
}

// Only the amount of parallel work is shared. Each observation still owns
// its descriptors, inventory and complete freshness check.
var activeCheckoutWalks atomic.Int64

func reuseCheckoutSnapshot(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	return reuseCheckout(ctx, options, previous, false)
}

// A periodic editor poll can keep small directories in their parent's
// bulk enumeration. It needs no parallel partitions and must not force a
// concurrent user request to walk its entire checkout serially.
func reusePolledCheckout(ctx context.Context, options Options, previous Snapshot) (Snapshot, bool, error) {
	return reuseCheckout(ctx, options, previous, true)
}

func reuseCheckout(ctx context.Context, options Options, previous Snapshot, periodic bool) (Snapshot, bool, error) {
	if !supportsShallowBulk || len(options.ShallowRoots) != 0 || !singleBulkTree(previous.reuseTree) {
		return reuseUnchangedSnapshot(ctx, options, previous)
	}
	tree := previous.reuseTree
	rootWorkers := 1
	if !periodic {
		active := activeCheckoutWalks.Add(1)
		defer activeCheckoutWalks.Add(-1)
		procs := runtime.GOMAXPROCS(0)
		if !keepCheckoutTogether(active, procs) {
			rootWorkers = checkoutRootWorkers(tree, procs)
		}
	}
	var edit *checkoutEdit
	root := tree.nodes[tree.roots[0]]
	if len(options.Roots) == 1 && len(options.GoCandidates) == 0 &&
		root.path == filepath.Clean(options.Roots[0]) && root.subtreeBytes == previous.Bytes {
		edit = &checkoutEdit{bytes: previous.Bytes}
	}
	snapshot, ok, err := reuseSnapshot(ctx, options, previous, rootWorkers, edit)
	if ok || err != nil || edit == nil || edit.path == "" {
		return snapshot, ok, err
	}
	return edit.verify(ctx, options, previous)
}

func singleBulkTree(tree *reuseManifest) bool {
	if tree == nil || tree.subtrees || len(tree.roots) != 1 || tree.directories < 2 {
		return false
	}
	index := tree.roots[0]
	root := tree.nodes[index]
	return root.path == root.base && root.directory >= 0 && new(bulkDirectoryProof).canMatchDeep(tree, index)
}

func keepCheckoutTogether(active int64, procs int) bool {
	// Splitting a wide directory turns its small leaves into independent
	// opens. Once concurrent walks already supply the available parallelism,
	// keep those children in their parent's APFS enumeration instead.
	return active > 1 && active > int64(procs/maximumParallelReuseWorkers)
}

// Zero selects the ordinary frontier partitions. On a large, branching
// checkout, split work below the open root so the parent enumeration can
// still prove small leaves. A recent file needs a byte check, so keep
// the scalar fallback local to its partition until that window passes.
func checkoutRootWorkers(tree *reuseManifest, procs int) int {
	if tree.directories < minimumParallelReuseEntries || tree.newestFile.After(time.Now().Add(-sourceModTimeCutoff)) {
		return 0
	}
	branches := 0
	for i := tree.nodes[tree.roots[0]].firstChild; i >= 0; i = tree.nodes[i].nextSibling {
		node := &tree.nodes[i]
		if node.subtreeSize >= checkoutSubtreeWork && node.subtreeSize > 1+node.childCount {
			branches++
			if branches == 2 {
				// Divide the available processors among the full walks
				// admitted by keepCheckoutTogether, including the caller.
				walks := max(1, procs/maximumParallelReuseWorkers)
				return min(6, procs/walks)
			}
		}
	}
	return 0
}

func reuseFrontier(tree *reuseManifest, keepRoot bool, procs int) ([]int, []int) {
	if keepRoot {
		return tree.roots, nil
	}
	return manifestFrontier(tree, min(procs, maximumParallelReuseWorkers)*4)
}

// The serial walk visits deep and explicit inputs before shallow roots.
// In a compact manifest, only a shallow file can lack its parent directory
// without having been requested explicitly.
func (o Options) compactGoHeaderLimit(path string, entries map[string]Fingerprint) int {
	limit := o.goHeaderLimit(path)
	if limit == 0 || entries[filepath.Dir(path)].Mode.IsDir() {
		return 0
	}
	if _, pinned := o.configurationBases[path]; pinned {
		for _, file := range o.Files {
			if filepath.Clean(file) == path {
				return 0
			}
		}
	}
	return limit
}

func reuseSnapshot(ctx context.Context, options Options, previous Snapshot, rootWorkers int, edit *checkoutEdit) (Snapshot, bool, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, failure(contextCode(err), err)
	}
	manifest := previous.reuseTree
	if !parallelReuseLayout(options, previous) || manifest == nil || len(manifest.nodes) != len(previous.Entries) || previous.Revision == "" {
		return Snapshot{}, false, nil
	}
	// Reuse cannot bypass limits that were lowered after publication. Fall back
	// so the complete scanner returns the ordinary bounded failure.
	if len(previous.Entries) > options.MaxFiles || previous.Bytes > options.MaxBytes {
		return Snapshot{}, false, nil
	}
	// Both the plan and the fingerprints are immutable. Recheck their
	// compatibility only when building a manifest or fixing its boundaries.
	if !manifest.headersReady || !sameGoHeaders(options.goHeaders, manifest.scope.goHeaders) {
		return Snapshot{}, false, nil
	}
	if !checkoutsStillNested(options, previous) {
		return Snapshot{}, false, nil
	}
	procs := runtime.GOMAXPROCS(0)
	frontier, prefixes := reuseFrontier(manifest, rootWorkers > 0, procs)
	if !validateReusePrefixes(ctx, options, manifest, previous.Entries, prefixes) {
		return Snapshot{}, false, nil
	}
	shallow := shallowReuse{roots: manifest.shallow}
	if !shallow.validate(ctx, options) {
		return Snapshot{}, false, nil
	}
	if !validateReuseExplicit(ctx, options, previous.Entries) {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, false, failure(contextCode(err), err)
		}
		return Snapshot{}, false, nil
	}
	workers := min(procs, maximumParallelReuseWorkers, len(frontier))
	partitions := manifestPartitions(manifest, frontier, workers)
	splitProofs := splitBulkProofs(manifest, partitions)
	var shared shallowProofScan
	if len(manifest.bulkShallow) != 0 {
		shared = options.shallowProofs.start(shallow.roots)
		defer shared.finish()
	}

	var changed atomic.Bool
	var group sync.WaitGroup
	group.Add(len(partitions))
	for _, partition := range partitions {
		go func() {
			defer group.Done()
			parents := reuseParentCache{options: options, manifest: manifest, opened: make(map[string]*os.Root),
				splitBulk: splitProofs, shared: shared, edit: edit}
			defer parents.close()
			if rootWorkers > 1 {
				parents.bulk.startWorkers(rootWorkers, edit)
			}
			for len(partition) != 0 {
				if changed.Load() {
					return
				}
				n := parents.validateNext(ctx, previous.Entries, partition)
				if n == 0 {
					changed.Store(true)
					return
				}
				partition = partition[n:]
			}
		}()
	}
	group.Wait()
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, failure(contextCode(err), err)
	}
	if changed.Load() || !validateReusePrefixes(ctx, options, manifest, previous.Entries, prefixes) ||
		!shallow.validate(ctx, options) || !validateReuseExplicit(ctx, options, previous.Entries) ||
		!checkoutsStillNested(options, previous) {
		return Snapshot{}, false, nil
	}
	// Every fingerprint in the previous revision has just been matched against
	// the live tree. With no out-of-tree package candidates, rebuilding the
	// same revision digest only serializes and hashes the complete manifest a
	// second time. Candidate presence is the one revision input that is not
	// represented by an entry, so retain the explicit comparison for that
	// scope and otherwise preserve the already proven revision.
	if len(options.GoCandidates) != 0 {
		providers, ok := reuseGoProviders(ctx, options)
		revision := reuseRevision(providers, manifest, previous.Entries)
		if !ok || revision != previous.Revision {
			return Snapshot{}, false, nil
		}
	}
	for path, pinned := range options.bindings {
		checked, err := checkPinnedPath(path, pinned)
		if err != nil || !checked {
			return Snapshot{}, false, nil
		}
	}

	roots := make(map[string]RootIdentity, len(options.Roots)+len(options.IdentityRoots)+len(options.ShallowRoots))
	for _, path := range slices.Concat(options.Roots, options.IdentityRoots, options.ShallowRoots) {
		path = filepath.Clean(path)
		pinned, ok := options.bindings[path]
		if !ok {
			return Snapshot{}, false, nil
		}
		roots[path] = RootIdentity{Physical: pinned.physical, Info: pinned.info}
	}
	if shallow.changed {
		updated := *manifest
		updated.shallow = shallow.roots
		manifest = &updated
	}
	return Snapshot{
		// Fingerprint maps are immutable after publication, so an unchanged
		// observation can share the exact map and compact validation plan.
		Entries:     previous.Entries,
		Revision:    previous.Revision,
		Bytes:       previous.Bytes,
		HashedBytes: manifest.hashedBytes,
		ReusedBytes: manifest.reusedBytes,
		Roots:       roots,
		reuseTree:   manifest,
		notListed:   previous.notListed,
		hidden:      previous.hidden,
	}, true, nil
}

func (c *reuseParentCache) validateNode(ctx context.Context, parent *os.Root, entries map[string]Fingerprint, index int) bool {
	if ctx.Err() != nil {
		return false
	}
	node := c.manifest.nodes[index]
	entry := entries[node.path]
	name := filepath.Base(node.path)
	if entry.Mode.IsDir() {
		if stream, opened := c.bulk.openVerifiedDeepChild(ctx, parent, name, entry.Mode, c.manifest, entries, index, c.cutoffTime()); stream != nil {
			valid := c.validateChildBinding(parent, name, opened)
			return stream.Close() == nil && valid
		}
	}
	info, err := parent.Lstat(name)
	if err != nil || info.Mode() != entry.Mode {
		return false
	}
	if node.notListed {
		return true
	}
	if entry.Mode.IsDir() {
		directory, opened, err := safefs.OpenDirectory(parent, name)
		if err != nil {
			return false
		}
		valid := os.SameFile(info, opened)
		if valid {
			valid = valid && c.validateDirectory(ctx, directory, opened, entries, index)
			for child := node.firstChild; valid && child >= 0; child = c.manifest.nodes[child].nextSibling {
				if !c.validateNode(ctx, directory, entries, int(child)) {
					valid = false
				}
			}
			if valid {
				after, err := directory.Stat(".")
				valid = err == nil && os.SameFile(opened, after) && c.validateDirectoryFence(opened, after)
			}
		}
		if valid {
			valid = c.validateChildBinding(parent, name, opened)
		}
		return directory.Close() == nil && valid
	}
	if c.validateFile(ctx, parent, name, node.path, info, entry) {
		return true
	}
	if c.edit != nil {
		c.edit.observe(ctx, c.options, parent, name, node.path, info, entry)
	}
	return false
}

func (c *reuseParentCache) validateFile(ctx context.Context, parent *os.Root, name, path string, info fs.FileInfo, entry Fingerprint) bool {
	if info.Size() != entry.Size || !info.ModTime().Equal(entry.Modified) {
		return false
	}
	if c.stableFile(info.ModTime()) || entry.NotRead() && irrelevantContent(name, entry.Size) {
		return true
	}
	var digest [sha256.Size]byte
	var after fs.FileInfo
	var headerBytes int
	var err error
	// The manifest-wide check has already matched HeaderBytes to the current scan plan.
	headerLimit := entry.HeaderBytes
	if headerLimit == 0 {
		digest, after, err = safefs.HashObservedFile(ctx, parent, name, info, entry.Size, c.buffer[:])
	} else {
		if headerLimit > len(c.buffer) {
			return false
		}
		digest, after, headerBytes, err = safefs.HashObservedPrefix(ctx, parent, name, info, entry.Size,
			c.buffer[:headerLimit], c.buffer[:], nil)
	}
	return err == nil && digest == entry.Digest && after.Size() == entry.Size && after.Mode() == entry.Mode &&
		after.ModTime().Equal(entry.Modified) && headerBytes == entry.HeaderBytes
}

func (c *reuseParentCache) validateRootNode(ctx context.Context, root *os.Root, entries map[string]Fingerprint, index int) bool {
	node := c.manifest.nodes[index]
	entry := entries[node.path]
	info, err := root.Stat(".")
	if err != nil || !entry.Mode.IsDir() || info.Mode() != entry.Mode {
		return false
	}
	if c.bulk.canMatchDeep(c.manifest, index) && c.validateBulkOpened(ctx, root, info, entries, index) {
		return true
	}
	// All workers have joined. Reopen a mismatched source through its
	// pinned parent to nominate an edit without repeating the whole walk.
	// A hint can only reject this proof. Acceptance of an edit requires
	// checkoutEdit.verify to check the entire successor separately.
	if c.edit != nil {
		if missed := c.edit.missed.Load(); missed > 0 && !c.validate(ctx, entries, int(missed)) {
			return false
		}
	}
	if !c.validateDirectory(ctx, root, info, entries, index) {
		return false
	}
	for child := node.firstChild; child >= 0; child = c.manifest.nodes[child].nextSibling {
		if !c.validateNode(ctx, root, entries, int(child)) {
			return false
		}
	}
	after, err := root.Stat(".")
	return err == nil && os.SameFile(info, after) && c.validateDirectoryFence(info, after)
}

func (c *reuseParentCache) validateBulkOpened(ctx context.Context, directory *os.Root, opened fs.FileInfo,
	entries map[string]Fingerprint, index int,
) bool {
	return c.bulk.matchesDeepTree(ctx, directory, opened, c.manifest, entries, index, c.cutoffTime())
}

func validateReuseDirectory(ctx context.Context, directory *os.Root, opened fs.FileInfo, manifest *reuseManifest, entries map[string]Fingerprint, index int) bool {
	if ctx.Err() != nil {
		return false
	}
	node := manifest.nodes[index]
	entry := entries[node.path]
	if opened.Mode() != entry.Mode {
		return false
	}
	names := make([]string, 0, node.childCount)
	if err := readDirectory(directory, func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name != ".git" {
			if len(names) == int(node.childCount)+manifest.skippable() {
				return fs.ErrInvalid
			}
			names = append(names, name)
		}
		return nil
	}); err != nil || len(names) < int(node.childCount) || ctx.Err() != nil {
		return false
	}
	slices.Sort(names)
	child := node.firstChild
	for _, name := range names {
		if child >= 0 && filepath.Base(manifest.nodes[child].path) == name {
			child = manifest.nodes[child].nextSibling
		} else if !manifest.skips(index, name) {
			return false
		}
	}
	return child < 0
}

func (observed *shallowReuse) validate(ctx context.Context, options Options) bool {
	cache := reuseParentCache{options: options, opened: make(map[string]*os.Root)}
	defer cache.close()
	for index, shallow := range observed.roots {
		if ctx.Err() != nil {
			return false
		}
		binding, bound := options.bindings[shallow.path]
		if !bound || binding.physical != shallow.path {
			return false
		}
		// Directory metadata keys the shared file proof only for a
		// selected bulk group. Membership itself is checked by enumeration.
		var before shallowDirectoryState
		qualified := false
		if shallow.bulkID != ([sha256.Size]byte{}) {
			before, qualified = observeShallowDirectory(binding)
		}
		root, ok := cache.base(shallow.path)
		if !ok {
			return false
		}
		if err := readDirectory(root, func(name string) error {
			_, expected := slices.BinarySearch(shallow.children, name)
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || expected {
				return nil
			}
			info, err := root.Lstat(name)
			if err != nil || !info.IsDir() {
				return fs.ErrInvalid
			}
			return nil
		}); err != nil {
			return false
		}
		var verified shallowDirectoryState
		if qualified && shallowDirectoryFilesystem(root) {
			if after, current := observeShallowDirectory(binding); current && before == after {
				verified = after
			}
		}
		if shallow.membership != verified {
			if !observed.changed {
				observed.roots = slices.Clone(observed.roots)
				observed.changed = true
			}
			observed.roots[index].membership = verified
		}
	}
	return true
}

func validateReuseExplicit(ctx context.Context, options Options, entries map[string]Fingerprint) bool {
	cache := reuseParentCache{options: options, opened: make(map[string]*os.Root)}
	defer cache.close()
	for _, path := range options.Files {
		if ctx.Err() != nil {
			return false
		}
		path = filepath.Clean(path)
		if _, exists := entries[path]; exists {
			continue
		}
		basePath := options.configurationBases[path]
		root, ok := cache.base(basePath)
		if !ok {
			return false
		}
		name, err := filepath.Rel(basePath, path)
		if err != nil {
			return false
		}
		if _, err := root.Lstat(name); err == nil || !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func reuseGoProviders(ctx context.Context, options Options) ([]string, bool) {
	cache := reuseParentCache{options: options, opened: make(map[string]*os.Root)}
	defer cache.close()
	providers := make([]string, 0, len(options.GoCandidates))
	for _, path := range options.GoCandidates {
		if ctx.Err() != nil {
			return nil, false
		}
		path = filepath.Clean(path)
		basePath := options.configurationBases[path]
		root, ok := cache.base(basePath)
		if !ok {
			return nil, false
		}
		name, err := filepath.Rel(basePath, path)
		if err != nil {
			return nil, false
		}
		found, err := hasGoSource(ctx, root, name, nil)
		if err != nil {
			return nil, false
		}
		if found {
			providers = append(providers, path)
		}
	}
	return providers, true
}

func reuseRevision(providers []string, manifest *reuseManifest, entries map[string]Fingerprint) string {
	hash := sha256.New()
	record := make([]byte, 0, 256)
	for _, path := range providers {
		record = strconv.AppendQuote(append(record[:0], "go-provider:"...), path)
		_, _ = hash.Write(append(record, '\n'))
	}
	for _, node := range manifest.nodes {
		record = appendFingerprint(record[:0], node.path, entries[node.path])
		_, _ = hash.Write(record)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func manifestChildren(manifest *reuseManifest, index int) []int {
	children := make([]int, 0, manifest.nodes[index].childCount)
	for child := manifest.nodes[index].firstChild; child >= 0; child = manifest.nodes[child].nextSibling {
		children = append(children, int(child))
	}
	return children
}

func manifestFrontier(manifest *reuseManifest, limit int) ([]int, []int) {
	frontier := slices.Clone(manifest.roots)
	prefixes := make([]int, 0, limit)
	total := int32(len(manifest.nodes))                   // #nosec G115 -- manifest construction bounded the node count by MaxInt32.
	target := max(int32(1), total/int32(max(1, limit/2))) // #nosec G115 -- limit is at most 64.
	for {
		largestAt := -1
		var largest int32
		for position, index := range frontier {
			node := manifest.nodes[index]
			if node.childCount != 0 && node.subtreeSize > largest {
				largestAt, largest = position, node.subtreeSize
			}
		}
		if largestAt < 0 || largest <= target {
			break
		}
		index := frontier[largestAt]
		prefixes = append(prefixes, index)
		frontier = slices.Delete(frontier, largestAt, largestAt+1)
		frontier = append(frontier, manifestChildren(manifest, index)...)
	}
	slices.SortFunc(frontier, func(left, right int) int {
		if order := strings.Compare(manifest.nodes[left].base, manifest.nodes[right].base); order != 0 {
			return order
		}
		return strings.Compare(manifest.nodes[left].path, manifest.nodes[right].path)
	})
	return frontier, prefixes
}

func manifestPartitions(manifest *reuseManifest, frontier []int, workers int) [][]int {
	if workers <= 0 || len(frontier) == 0 {
		return nil
	}
	var total int64
	for _, index := range frontier {
		total += int64(manifest.nodes[index].subtreeSize)
	}
	target := max(int64(1), (total+int64(workers)-1)/int64(workers))
	partitions := make([][]int, 1, workers)
	var weight int64
	for _, index := range frontier {
		if weight >= target && len(partitions) < workers {
			partitions = append(partitions, nil)
			weight = 0
		}
		position := len(partitions) - 1
		partitions[position] = append(partitions[position], index)
		weight += int64(manifest.nodes[index].subtreeSize)
	}
	return partitions
}

func validateReusePrefixes(ctx context.Context, options Options, manifest *reuseManifest, entries map[string]Fingerprint,
	prefixes []int,
) bool {
	cache := reuseParentCache{options: options, manifest: manifest, opened: make(map[string]*os.Root)}
	defer cache.close()
	for _, index := range prefixes {
		if !cache.validateShallowNode(ctx, entries, index) {
			return false
		}
	}
	return true
}

// A directory can straddle contiguous worker partitions. Its two bulk passes
// cover every selected sibling, including those assigned to another worker.
// Share only that proof within this observation. A failed bulk attempt leaves
// each worker responsible for the ordinary scalar checks on its own files.
type sharedBulkProof struct {
	once    sync.Once
	current bool
}

func (p *sharedBulkProof) check(verify func() bool) bool {
	if p == nil {
		return verify()
	}
	p.once.Do(func() { p.current = verify() })
	return p.current
}

func splitBulkProofs(manifest *reuseManifest, partitions [][]int) map[string]*sharedBulkProof {
	if len(manifest.bulkShallow) == 0 {
		return nil
	}
	var shared map[string]*sharedBulkProof
	// manifestFrontier sorts by base before manifestPartitions slices its
	// ordered sequence. Only a group spanning a boundary can have two owners.
	for i := 1; i < len(partitions); i++ {
		previous, next := partitions[i-1], partitions[i]
		base := manifest.nodes[next[0]].base
		if base != manifest.nodes[previous[len(previous)-1]].base {
			continue
		}
		if _, bulk := manifest.bulkShallow[base]; !bulk || shared[base] != nil {
			continue
		}
		if shared == nil {
			shared = make(map[string]*sharedBulkProof)
		}
		shared[base] = new(sharedBulkProof)
	}
	return shared
}

type reuseParentCache struct {
	edit        *checkoutEdit
	splitBulk   map[string]*sharedBulkProof
	shared      shallowProofScan
	bulk        bulkDirectoryProof
	shallowPath string
	shallowOK   bool
	options     Options
	manifest    *reuseManifest
	opened      map[string]*os.Root
	cutoff      time.Time
	buffer      [32 << 10]byte
}

// validateNext returns the number of verified nodes to consume from a
// nonempty partition. Zero means the snapshot cannot be reused.
func (c *reuseParentCache) validateNext(ctx context.Context, entries map[string]Fingerprint, partition []int) int {
	n, missed := c.matchSiblings(ctx, entries, partition)
	if n != 0 && !missed {
		return n
	}
	// A new parent can start a new group. A failed proof for a sibling
	// must go straight to individual validation instead of retrying it.
	if !c.validate(ctx, entries, partition[n]) {
		return 0
	}
	return n + 1
}

func (c *reuseParentCache) validate(ctx context.Context, entries map[string]Fingerprint, index int) bool {
	node := c.manifest.nodes[index]
	if node.path == node.base {
		root, ok := c.base(node.base)
		return ok && c.validateRootNode(ctx, root, entries, index)
	}
	if supportsShallowBulk {
		if group, ok := c.manifest.bulkShallow[node.base]; ok {
			root := c.manifest.shallow[group]
			if _, selected := slices.BinarySearch(root.bulkFiles, index); selected {
				if c.shallowPath != root.path {
					parent, ok := c.parent(index)
					if !ok {
						return false
					}
					c.shallowPath = root.path
					c.shallowOK = c.splitBulk[root.path].check(func() bool {
						return c.shared.check(ctx, group, func() bool {
							return c.bulk.matchesShallow(ctx, parent, c.manifest, entries, root.bulkFiles)
						})
					})
				}
				if c.shallowOK {
					return ctx.Err() == nil
				}
			}
		}
	}
	parent, ok := c.parent(index)
	return ok && c.validateNode(ctx, parent, entries, index)
}

func (c *reuseParentCache) validateDirectory(ctx context.Context, directory *os.Root, info fs.FileInfo,
	entries map[string]Fingerprint, index int,
) bool {
	if c.manifest.subtrees {
		identity, err := directoryIdentity(directory, info)
		if err != nil || identity != entries[c.manifest.nodes[index].path].DirectoryIdentity {
			return false
		}
	}
	return validateReuseDirectory(ctx, directory, info, c.manifest, entries, index)
}

func (c *reuseParentCache) validateChildBinding(parent *os.Root, name string, opened fs.FileInfo) bool {
	after, err := parent.Lstat(name)
	return err == nil && os.SameFile(opened, after) && c.validateDirectoryFence(opened, after)
}

func (c *reuseParentCache) validateDirectoryFence(before, after fs.FileInfo) bool {
	return after.Mode() == before.Mode() && after.Size() == before.Size() && after.ModTime().Equal(before.ModTime())
}

func (c *reuseParentCache) stableFile(modified time.Time) bool {
	return !modified.After(c.cutoffTime())
}

func (c *reuseParentCache) cutoffTime() time.Time {
	if c.cutoff.IsZero() {
		c.cutoff = time.Now().Add(-sourceModTimeCutoff)
	}
	return c.cutoff
}

func (c *reuseParentCache) validateShallowNode(ctx context.Context, entries map[string]Fingerprint, index int) bool {
	if ctx.Err() != nil {
		return false
	}
	node := c.manifest.nodes[index]
	if node.path == node.base {
		root, ok := c.base(node.base)
		if !ok {
			return false
		}
		info, err := root.Stat(".")
		return err == nil && c.validateDirectory(ctx, root, info, entries, index)
	}
	parent, ok := c.parent(index)
	if !ok {
		return false
	}
	entry := entries[node.path]
	name := filepath.Base(node.path)
	info, err := parent.Lstat(name)
	if err != nil || info.Mode() != entry.Mode || !entry.Mode.IsDir() {
		return false
	}
	directory, opened, err := safefs.OpenDirectory(parent, name)
	if err != nil {
		return false
	}
	valid := os.SameFile(info, opened) && c.validateDirectory(ctx, directory, opened, entries, index)
	return directory.Close() == nil && valid
}

func (c *reuseParentCache) parent(index int) (*os.Root, bool) {
	node := c.manifest.nodes[index]
	root, ok := c.base(node.base)
	if !ok {
		return nil, false
	}
	parentPath := filepath.Dir(node.path)
	if parentPath == node.base {
		return root, true
	}
	if parent, ok := c.opened[parentPath]; ok {
		return parent, true
	}
	relative, err := filepath.Rel(node.base, parentPath)
	if err != nil || filepath.IsAbs(relative) || relative == ".." || len(relative) > 2 && relative[:3] == ".."+string(filepath.Separator) {
		return nil, false
	}
	parent, err := root.OpenRoot(relative + string(filepath.Separator) + ".")
	if err != nil {
		return nil, false
	}
	c.remember(parentPath, parent)
	return parent, true
}

func (c *reuseParentCache) base(path string) (*os.Root, bool) {
	if root, ok := c.opened[path]; ok {
		return root, true
	}
	binding, ok := c.options.bindings[path]
	if !ok || path != binding.physical {
		return nil, false
	}
	root, err := safefs.OpenRoot(binding.physical)
	if err != nil {
		return nil, false
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(binding.info, info) {
		if closeErr := root.Close(); closeErr != nil {
			return nil, false
		}
		return nil, false
	}
	c.remember(path, root)
	return root, true
}

func (c *reuseParentCache) remember(path string, root *os.Root) {
	if len(c.opened) >= maximumCachedReuseRoots {
		c.close()
		c.opened = make(map[string]*os.Root)
	}
	c.opened[path] = root
}

func (c *reuseParentCache) close() {
	for _, root := range c.opened {
		if err := root.Close(); err != nil {
			continue
		}
	}
	clear(c.opened)
}
