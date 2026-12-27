// Package watch implements bounded, client-owned polling subscriptions. It
// intentionally does not depend on server-side fsnotify or repository ignores.
package watch

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

type Options struct {
	Roots []string
	// ShallowRoots cover immediate files whose names and content affect package discovery.
	ShallowRoots  []string
	IdentityRoots []string
	Files         []string
	// GoCandidates report source-file presence in possible package directories.
	// These directories may be missing, and their source bytes are never read.
	GoCandidates  []string
	ExcludedRoots []string
	Filters       []string
	FilterRoot    string
	// LinkRoot is the selected checkout. A symbolic link in the inventory may
	// name a regular file anywhere in it, which then becomes readable under the
	// link name. The checkout itself does not become a read root.
	LinkRoot string
	// LinkExcludedRoots limit linked files in addition to ExcludedRoots.
	LinkExcludedRoots  []string
	MaxFiles           int
	MaxBytes           int64
	MaxRegistrations   int
	bindings           map[string]rootBinding
	configurationBases map[string]string
	excludedPhysical   []string
	linkBinding        rootBinding
	excludedLinks      []string // Original and physical spellings.
	goHeaders          *goHeaderPlan
	shallowProofs      *SharedShallowProofs
	checkoutCursors    *checkoutDirectoryCursors
	restartShallowSeed map[string]Fingerprint

	// IgnoreAncestorGoWork suppresses an inactive subscription above FilterRoot
	// when workspace discovery is explicitly disabled. It grants no read scope.
	IgnoreAncestorGoWork bool
}

// SnapshotValidation checks a successor inventory. A non-nil sameInputs proof
// may establish that two complete observations have the same Go inputs.
type SnapshotValidation func(context.Context, SnapshotInputProof) error

// SnapshotInputProof compares Go inputs in two complete observations.
type SnapshotInputProof func(Snapshot, Snapshot) bool

// WithSharedShallowProofs lets overlapping observations of the supplied
// external scope share exact native file checks. Scope and freshness fences
// are still evaluated independently for each observation.
func (o Options) WithSharedShallowProofs(proofs *SharedShallowProofs) Options {
	o.shallowProofs = proofs
	return o
}

type rootBinding struct {
	physical    string
	info        fs.FileInfo
	incarnation string // Required when a full scan releases this root between observations.
}

// SamePinnedScope reports whether two observations can use the same filesystem
// authority. Matching path strings alone cannot establish root incarnation.
func (o Options) SamePinnedScope(other Options) bool {
	if o.bindings == nil || other.bindings == nil || len(o.bindings) != len(other.bindings) ||
		o.MaxFiles != other.MaxFiles || o.MaxBytes != other.MaxBytes || o.MaxRegistrations != other.MaxRegistrations ||
		o.FilterRoot != other.FilterRoot || !sameGoHeaders(o.goHeaders, other.goHeaders) || !slices.Equal(o.Roots, other.Roots) ||
		!slices.Equal(o.ShallowRoots, other.ShallowRoots) || !slices.Equal(o.IdentityRoots, other.IdentityRoots) ||
		!slices.Equal(o.Files, other.Files) || !slices.Equal(o.GoCandidates, other.GoCandidates) || !slices.Equal(o.ExcludedRoots, other.ExcludedRoots) ||
		!slices.Equal(o.Filters, other.Filters) || !slices.Equal(o.excludedPhysical, other.excludedPhysical) ||
		!maps.Equal(o.configurationBases, other.configurationBases) || !o.sameLinks(other) {
		return false
	}
	for path, binding := range o.bindings {
		candidate, ok := other.bindings[path]
		if !ok || candidate.physical != binding.physical || candidate.incarnation != binding.incarnation ||
			!os.SameFile(candidate.info, binding.info) {
			return false
		}
	}
	return true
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
	options.configurationBases = make(map[string]string, len(options.Files)+len(options.GoCandidates))
	bind := func(root string, shallow bool) error {
		physical, err := filepath.EvalSymlinks(root)
		if err != nil {
			return failure(contract.CodeUnavailableRoot, err)
		}
		checkIncarnation := runtime.GOOS == "darwin" && shallow && filepath.Clean(root) == physical
		info, incarnation, err := rootBindingInfo(physical, checkIncarnation)
		if err != nil || !info.IsDir() || !os.SameFile(info, info) {
			return failure(contract.CodeUnavailableRoot, err)
		}
		options.bindings[filepath.Clean(root)] = rootBinding{physical: physical, info: info, incarnation: incarnation}
		return nil
	}
	for _, root := range options.Roots {
		if err := bind(root, false); err != nil {
			return Options{}, err
		}
	}
	for _, root := range options.ShallowRoots {
		if err := bind(root, true); err != nil {
			return Options{}, err
		}
	}
	for _, root := range options.IdentityRoots {
		if err := bind(root, false); err != nil {
			return Options{}, err
		}
	}
	for _, file := range slices.Concat(options.Files, options.GoCandidates) {
		base := ""
		for _, root := range options.Roots {
			if Within(root, file) && len(root) > len(base) {
				base = root
			}
		}
		if base == "" {
			base = filepath.Dir(file)
			for {
				if _, bound := options.bindings[base]; bound {
					break
				}
				_, err := rootInfo(base)
				if err == nil {
					break
				}
				parent := filepath.Dir(base)
				if (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)) || parent == base {
					return Options{}, failure(contract.CodeUnavailableRoot, err)
				}
				base = parent
			}
			if _, bound := options.bindings[base]; !bound {
				if err := bind(base, false); err != nil {
					return Options{}, err
				}
			}
		}
		options.configurationBases[filepath.Clean(file)] = filepath.Clean(base)
	}
	for _, excluded := range options.ExcludedRoots {
		physical, err := physicalExclusion(excluded)
		if err != nil {
			return Options{}, failure(contract.CodeUnavailableRoot, err)
		}
		options.excludedPhysical = append(options.excludedPhysical, physical)
	}
	if err := bindLinks(&options); err != nil {
		return Options{}, err
	}
	return options, nil
}

// Exclusions need both their original spelling and a pinned physical spelling:
// traversal and symlink authorities use physical paths, while selected paths
// retain logical aliases. Preserve absent exclusions by resolving their nearest
// existing ancestor; later creation must not silently grant that scope.
func physicalExclusion(path string) (string, error) {
	ancestor := filepath.Clean(path)
	var suffix []string
	for {
		physical, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			for _, component := range slices.Backward(suffix) {
				physical = filepath.Join(physical, component)
			}
			return physical, nil
		}
		parent := filepath.Dir(ancestor)
		if !errors.Is(err, os.ErrNotExist) || parent == ancestor {
			return "", err
		}
		suffix = append(suffix, filepath.Base(ancestor))
		ancestor = parent
	}
}

// File.Stat materializes identity while the shared handle is open. On Windows,
// os.Stat defers identity lookup to SameFile, which opens a share-denying handle
// and may fail simply because another process is using this directory as cwd.
func rootInfo(path string) (fs.FileInfo, error) {
	info, _, err := rootBindingInfo(path, false)
	return info, err
}

func rootBindingInfo(path string, checkIncarnation bool) (fs.FileInfo, string, error) {
	directory, err := safefs.OpenRoot(path)
	if err != nil {
		return nil, "", err
	}
	info, statErr := directory.Stat(".")
	var incarnation string
	// APFS allocates filesystem object identifiers from a per-volume
	// counter. Other filesystems can reuse an inode and report the same
	// creation timestamp, so they keep the pinned descriptor during a scan.
	if statErr == nil && checkIncarnation && shallowDirectoryFilesystem(directory) {
		identity, err := directoryIdentity(directory, info)
		if err == nil && !strings.HasSuffix(identity, ":0:0") {
			incarnation = identity
		}
	}
	return info, incarnation, errors.Join(statErr, directory.Close())
}

type Fingerprint struct {
	Digest            [sha256.Size]byte
	ReuseIdentity     [reuseIdentitySize]byte `json:"-"`
	Size              int64
	Mode              fs.FileMode
	Modified          time.Time
	DirectoryIdentity string
	HeaderBytes       int
}

// MatchesSavedRead checks the open file against the same size, time, and
// young-file rules used by the inventory that supplied this fingerprint.
func (f Fingerprint) MatchesSavedRead(info fs.FileInfo, content []byte, now time.Time) bool {
	if info.Size() != f.Size || !info.ModTime().Equal(f.Modified) {
		return false
	}
	if f.Modified.Before(now.Add(-sourceModTimeCutoff)) {
		return true
	}
	if f.HeaderBytes > 0 {
		if f.HeaderBytes > len(content) {
			return false
		}
		content = content[:f.HeaderBytes]
	}
	return f.MatchesContent(content)
}

const reuseIdentitySize = sha256.Size / 2

type Snapshot struct {
	Entries     map[string]Fingerprint
	Revision    string
	Bytes       int64
	HashedBytes int64
	ReusedBytes int64
	Roots       map[string]RootIdentity
	// HasAliases reports that the scan followed a symbolic link.
	HasAliases bool
	// GoAliases reports that a followed link can decide which packages the Go
	// command finds or what it reads for them. Linked data files and linked
	// testdata directories without Go inputs do not set it.
	GoAliases   bool
	goLinks     map[string]string // Loader link to its sibling directory, or an empty target when unproven.
	fileAliases *observedFileAliases
	reuseTree   *reuseManifest
	notListed   []string // Sorted directories without a listing.
	hidden      []string // Sorted hidden directories with a listing.
}

// RootIdentity is an in-memory observation used by proposal validation. It is
// neither persisted nor exposed in protocol metadata.
type RootIdentity struct {
	Physical string
	Info     fs.FileInfo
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

// ArgumentPath returns the path that an argument of a tool names. An agent can
// give a file URI, and a relative path counts from root. The result still needs
// the checks of a path from outside.
func ArgumentPath(root, value string) string {
	if strings.HasPrefix(value, "file://") {
		if path, err := URIPath(value); err == nil {
			return path
		}
		return value
	}
	if value == "" || root == "" || filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(root, value)
}

// Within compares path components, never string prefixes. Inputs must already
// be canonical when it is used for an access decision.
func Within(root, path string) bool {
	if runtime.GOOS == "windows" {
		root, path = strings.ToLower(root), strings.ToLower(path)
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func cloneOptions(o Options) Options {
	o.Roots = slices.Clone(o.Roots)
	o.ShallowRoots = slices.Clone(o.ShallowRoots)
	o.IdentityRoots = slices.Clone(o.IdentityRoots)
	o.Files = slices.Clone(o.Files)
	o.GoCandidates = slices.Clone(o.GoCandidates)
	o.ExcludedRoots = slices.Clone(o.ExcludedRoots)
	o.excludedPhysical = slices.Clone(o.excludedPhysical)
	o.LinkExcludedRoots = slices.Clone(o.LinkExcludedRoots)
	o.excludedLinks = slices.Clone(o.excludedLinks)
	o.Filters = slices.Clone(o.Filters)
	o.bindings = maps.Clone(o.bindings)
	o.configurationBases = maps.Clone(o.configurationBases)
	return o
}

func validateOptions(o Options) error {
	if len(o.Roots)+len(o.ShallowRoots)+len(o.Files)+len(o.GoCandidates) == 0 || o.MaxFiles <= 0 || o.MaxBytes <= 0 || o.MaxRegistrations <= 0 {
		return failure(contract.CodeInvalidConfiguration, nil)
	}
	if len(o.GoCandidates) > o.MaxFiles {
		return budgetFailure(nil)
	}
	paths := append(append(slices.Clone(o.Roots), o.Files...), o.ExcludedRoots...)
	paths = append(paths, o.ShallowRoots...)
	paths = append(paths, o.IdentityRoots...)
	paths = append(paths, o.GoCandidates...)
	paths = append(paths, o.LinkExcludedRoots...)
	for _, root := range []string{o.FilterRoot, o.LinkRoot} {
		if root != "" {
			paths = append(paths, root)
		}
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) || strings.ContainsRune(p, 0) {
			return failure(contract.CodeInvalidConfiguration, nil)
		}
	}
	return nil
}

// excludedRoot runs for every path of a scan, and a repository can have dozens
// of worktrees. Comparing cleaned names is much cheaper than Within.
func excludedRoot(o Options, path string) bool {
	if len(o.ExcludedRoots)+len(o.excludedPhysical) == 0 {
		return false
	}
	path = comparableDirectory(path)
	below := func(root string) bool { return strings.HasPrefix(path, comparableDirectory(root)) }
	return slices.ContainsFunc(o.ExcludedRoots, below) || slices.ContainsFunc(o.excludedPhysical, below)
}

// comparableDirectory ends with a separator, so that "a" is no prefix of "ab".
func comparableDirectory(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return strings.TrimSuffix(path, string(filepath.Separator)) + string(filepath.Separator)
}

type directoryFilter struct {
	include    bool
	pattern    string
	expression *regexp.Regexp
	// name is set for "-**/name", which excludes every path below the
	// filter root that has name as a component.
	name string
}

type directoryFilters struct {
	ordered []directoryFilter
	paths   []string
}

func parseFilters(values []string) (directoryFilters, error) {
	filters := make([]directoryFilter, 0, len(values))
	for _, value := range values {
		if len(value) == 0 || (value[0] != '+' && value[0] != '-') {
			return directoryFilters{}, failure(contract.CodeInvalidConfiguration, nil)
		}
		pattern := strings.TrimSuffix(filepath.ToSlash(value[1:]), "/")
		if pattern == "" {
			pattern = "**"
		}
		expression, err := compileGlob(pattern)
		if err != nil {
			return directoryFilters{}, failure(contract.CodeInvalidConfiguration, err)
		}
		name, _ := excludedName(value)
		filters = append(filters, directoryFilter{include: value[0] == '+', pattern: pattern, expression: expression, name: name})
	}
	return directoryFilters{ordered: filters, paths: selectedDirectories(filters)}, nil
}

// A leading exclusion of everything followed by literal inclusions is
// independent of order. Keep the validated rules for all other cases.
func selectedDirectories(filters []directoryFilter) []string {
	if len(filters) < 2 || filters[0].include || filters[0].pattern != "**" {
		return nil
	}
	paths := make([]string, 0, len(filters)-1)
	for _, rule := range filters[1:] {
		if !rule.include || !fs.ValidPath(rule.pattern) || strings.ContainsAny(rule.pattern, "*?[{") {
			return nil
		}
		paths = append(paths, rule.pattern)
	}
	slices.Sort(paths)
	return paths
}

// A match on the path or an ancestor selects the entire subtree. A
// strict ancestor of a selected path must still be walked. Search with
// the slash so a sibling such as "lib-extra" cannot hide "lib/pkg".
func selectLiteralDirectory(paths []string, relative string) (include, descend bool) {
	for candidate := relative; ; {
		if _, ok := slices.BinarySearch(paths, candidate); ok {
			return true, true
		}
		i := strings.LastIndexByte(candidate, '/')
		if i < 0 {
			break
		}
		candidate = candidate[:i]
	}
	if relative == "." {
		return false, true
	}
	prefix := relative + "/"
	i, _ := slices.BinarySearch(paths, prefix)
	return false, i < len(paths) && strings.HasPrefix(paths[i], prefix)
}

// excludedName returns name for a filter of the form "-**/name" where name is
// one literal path component. gopls's default "-**/node_modules" is one.
func excludedName(filter string) (string, bool) {
	pattern, exclusion := strings.CutPrefix(filter, "-")
	if !exclusion {
		return "", false
	}
	name, ok := strings.CutPrefix(strings.TrimSuffix(filepath.ToSlash(pattern), "/"), "**/")
	if !ok || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\*?[]{},`) {
		return "", false
	}
	return name, true
}

// unfilteredProofs reports whether a proof against an earlier inventory of
// this scope may run as in an unfiltered scope. That holds when every filter
// excludes a literal name at any depth. The earlier inventory then has no path
// with such a name below the filter root, and a proof that finds one in a
// listing skips it; see reuseManifest.skips.
func (o Options) unfilteredProofs() bool {
	return !slices.ContainsFunc(o.Filters, func(filter string) bool {
		_, ok := excludedName(filter)
		return !ok
	})
}

// excludedNames returns the names excluded by filters that only exclude
// literal names, or nil for any other filters.
func (o Options) excludedNames() []string {
	if !o.unfilteredProofs() {
		return nil
	}
	names := make([]string, 0, len(o.Filters))
	for _, filter := range o.Filters {
		name, _ := excludedName(filter)
		names = append(names, name)
	}
	return names
}

// filterByNames decides filters that each exclude one literal name. It
// matches the general rule without a regular expression per path component.
func filterByNames(filters []directoryFilter, relative string) (excluded, ok bool) {
	for _, filter := range filters {
		if filter.name == "" {
			return false, false
		}
	}
	if relative == "." {
		return false, true
	}
	for part := range strings.SplitSeq(relative, "/") {
		for _, filter := range filters {
			if part == filter.name {
				return true, true
			}
		}
	}
	return false, true
}

// selects applies the directory filters of a scope to one path.
func (s directoryFilters) selects(options Options, logical string) (include, descend bool) {
	if len(s.ordered) == 0 {
		return true, true
	}
	roots := options.Roots
	if options.FilterRoot != "" {
		roots = []string{options.FilterRoot}
	}
	return filterPath(roots, s, logical)
}

// Exclusions prune subtrees unless a later inclusion may select a descendant.
// Matching ancestors implements gopls' ordered directory-prefix semantics.
func filterPath(roots []string, set directoryFilters, path string) (include, descend bool) {
	filters := set.ordered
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
		// Glob ** uses dot, which does not match a newline. A regexp
		// also decodes invalid UTF-8 bytes as replacement characters.
		if len(set.paths) != 0 && !strings.ContainsAny(relative, "\n\uFFFD") {
			return selectLiteralDirectory(set.paths, relative)
		}
		if excluded, ok := filterByNames(filters, relative); ok {
			return !excluded, !excluded
		}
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

// names reports whether an inclusion selects a directory by its own path or
// selects something below it. An inclusion of a parent does not count.
func (s directoryFilters) names(relative string) bool {
	return slices.ContainsFunc(s.ordered, func(filter directoryFilter) bool {
		return filter.include && (filter.expression.MatchString(relative) || strings.HasPrefix(filter.pattern, relative+"/"))
	})
}

func Diff(before, after Snapshot) []Event {
	events := make([]Event, 0)
	if reflect.ValueOf(before.Entries).UnsafePointer() == reflect.ValueOf(after.Entries).UnsafePointer() {
		return events // An unchanged observation returns the same entries.
	}
	for path, now := range after.Entries {
		old, exists := before.Entries[path]
		if !exists {
			events = append(events, Event{URI: PathURI(path), Type: Created})
		} else if !old.SameObservation(now) {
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

// SameObservation compares the inputs represented by two independently
// verified fingerprints.
func (f Fingerprint) SameObservation(other Fingerprint) bool {
	// ReuseIdentity is a private validation accelerator, not observable file
	// state. In particular, a child change advances its parent directory's
	// change identity without changing that directory's semantic fingerprint.
	other.ReuseIdentity = f.ReuseIdentity
	return f == other
}

// Untouched reports whether nothing was written between two inventories of the
// same scope. Where the platform records it, this includes a file with its old
// content again and a file that existed only for a moment. A revision cannot
// show either of them.
func Untouched(before, after Snapshot) bool {
	return before.Revision == after.Revision && maps.Equal(before.Entries, after.Entries)
}

func failure(code contract.Code, cause error) error {
	return contract.NewError(code, contract.Identity{}, cause)
}

var errOverBudget = errors.New("the inventory exceeds its budget")

// budgetFailure reports an inventory above MaxFiles or MaxBytes.
func budgetFailure(cause error) error {
	return contract.NewInventoryBudgetError(contract.Identity{}, nil, errors.Join(errOverBudget, cause))
}

func contextCode(err error) contract.Code {
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.CodeTimeout
	}
	return contract.CodeCancelled
}
