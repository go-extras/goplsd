// Package editguard validates proposals without applying edits. Readable Go
// dependencies do not confer write permission, and every returned proposal
// retains the context and content preconditions against which it was checked.
package editguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

const AuditedBackend = "gopls/v0.24.0"

type Effect string

const (
	ReadOnly         Effect = "read_only"
	ProposalOnly     Effect = "proposal_only"
	DeniedSubprocess Effect = "denied_subprocess"
)

// NativeAudit is the complete v0.24.0 semantic tool surface, including optional
// tools, and the tools that only the embedded core has. A new tool requires a
// new audit rather than inheriting permission.
// The returned map is a copy so callers cannot change the policy.
func NativeAudit() map[string]Effect {
	return map[string]Effect{
		"go_workspace": ReadOnly, "go_package_api": ReadOnly,
		"go_search": ReadOnly, "go_symbol_references": ReadOnly,
		"go_file_context": ReadOnly, "go_context": ReadOnly,
		"go_file_metadata": ReadOnly, "go_references": ReadOnly,
		"go_diagnostics": ProposalOnly, "go_file_diagnostics": ProposalOnly,
		"go_rename_symbol": ProposalOnly, "go_vulncheck": DeniedSubprocess,
		// Only in the embedded core.
		"go_call_hierarchy": ReadOnly, "go_symbol_source": ReadOnly,
	}
}

func Classify(name string) (Effect, error) {
	effect, found := NativeAudit()[name]
	if !found {
		return "", contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	if effect == DeniedSubprocess {
		return effect, contract.NewScanRefusedError()
	}
	return effect, nil
}

type Policy struct {
	Identity      contract.Identity
	ProfileKey    string
	OriginClient  string
	DiskRevision  string
	Root          string // Relative paths in arguments count from here.
	ReadRoots     []string
	EditRoots     []string
	ModuleRoots   []string // The main modules. Each can be a repository of its own.
	ExcludedRoots []string
	Snapshot      watch.Snapshot
	MaxBytes      int
	MaxFiles      int
}

type Precondition struct {
	URI     string `json:"uri"`
	Exists  bool   `json:"exists"`
	SHA256  string `json:"sha256,omitempty"`
	Version *int32 `json:"version,omitempty"`
}

type Proposal struct {
	Identity      contract.Identity `json:"identity"`
	ProfileKey    string            `json:"profileKey"`
	OriginClient  string            `json:"originClient"`
	DiskRevision  string            `json:"diskRevision"`
	Preconditions []Precondition    `json:"preconditions"`
}

type validator struct {
	documents     map[string]Document
	policy        Policy
	preconditions map[string]Precondition
	aliases       map[string]string
}

func newValidator(policy Policy) (*validator, error) {
	if policy.Identity.ContextID == "" || policy.Identity.BackendEpoch == 0 || policy.Identity.Generation == 0 || policy.ProfileKey == "" || policy.OriginClient == "" || policy.DiskRevision == "" || policy.DiskRevision != policy.Snapshot.Revision || len(policy.EditRoots) == 0 || policy.MaxBytes < 1 || policy.MaxFiles < 1 {
		return nil, contract.NewError(contract.CodeInvalidConfiguration, policy.Identity, nil)
	}
	return &validator{policy: policy, preconditions: make(map[string]Precondition), aliases: make(map[string]string)}, nil
}

func (v *validator) failure(code contract.Code, cause error) error {
	return contract.NewError(code, v.policy.Identity, cause)
}

func canonical(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\n\r") {
		return "", contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	path = filepath.Clean(path)
	if safefs.IsDirectPath(path) {
		return path, nil
	}
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for _, part := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, part)
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		tail = append(tail, filepath.Base(path))
		path = parent
	}
}

// ResolveReadURI enforces pinned logical and physical read scope, including
// missing unsaved files and mandatory exclusions, without applying an edit.
func ResolveReadURI(policy Policy, uri string) (string, error) {
	v, err := newValidator(policy)
	if err != nil {
		return "", err
	}
	return v.uri(uri, false)
}

// target checks logical ancestry and physical boundaries. The selected root may
// appear through an ancestor alias (such as /var on macOS), but the resolved
// target must remain inside that root. Missing destinations resolve through the
// nearest existing ancestor so a symlinked parent cannot escape.
// An inventoried link to a checkout file outside the read roots is readable
// under its link name, which target then returns. Neither of its names is
// editable, also when the edit roots cover the file it names.
func (v *validator) target(path string, edit bool) (string, error) {
	resolved, err := canonical(path)
	if err != nil {
		return "", v.failure(contract.CodePermissionDenied, err)
	}
	link, linked := v.linkedFile(path)
	if edit && (linked || v.policy.Snapshot.LinkedTarget(resolved)) {
		return "", v.failure(contract.CodePermissionDenied, nil)
	}
	if linked && link.target != resolved {
		// The link changed after the inventory that this policy holds.
		return "", v.failure(contract.CodeNotReady, nil)
	}
	roots := v.policy.ReadRoots
	if edit {
		roots = v.policy.EditRoots
	}
	allowed := false
	for _, root := range roots {
		physical, err := canonical(root)
		if err != nil {
			return "", v.failure(contract.CodeUnavailableRoot, err)
		}
		if expected, ok := v.capturedRoot(root); !ok || physical != expected {
			return "", v.failure(contract.CodeUnavailableRoot, nil)
		}
		if (watch.Within(root, path) || withinPhysical(physical, path)) && watch.Within(physical, resolved) {
			// Git control files are never source. A new hook, attributes or
			// gitdir file there would change how Git treats the checkout.
			if edit && (gitControlled(physical, resolved) || gitControlled(root, path)) {
				return "", v.failure(contract.CodePermissionDenied, nil)
			}
			allowed = true
		}
	}
	if !allowed && linked {
		resolved, allowed = link.path, true
	}
	if !allowed {
		return "", contract.NewOutsideProjectError(v.policy.Identity, nil)
	}
	for _, excluded := range v.policy.ExcludedRoots {
		physical, err := canonical(excluded)
		if err != nil {
			return "", v.failure(contract.CodeUnavailableRoot, err)
		}
		// Check the original ancestry too: an excluded checkout can contain a
		// symlink back into the selected root, including through an outer alias.
		if watch.Within(excluded, path) || withinPhysical(physical, path) || withinPhysical(physical, resolved) {
			return "", contract.NewNotListedError(v.policy.Identity, nil)
		}
	}
	if edit {
		if err := v.sameRepository(resolved); err != nil {
			return "", err
		}
	}
	if err := v.sameCheckout(path, resolved, roots); err != nil {
		return "", err
	}
	return resolved, nil
}

// sameRepository refuses an edit in another Git repository below an edit root,
// such as a clone or a submodule that a replace directive selects. A repository
// with a main module is the subject of the project itself, and one without any
// module is a part of the module around it.
func (v *validator) sameRepository(resolved string) error {
	stops, err := v.fileInfos(v.policy.EditRoots)
	if err != nil {
		return err
	}
	module := false
	for directory := filepath.Dir(resolved); directory != filepath.Dir(directory); directory = filepath.Dir(directory) {
		if info, err := os.Stat(directory); err == nil && slices.ContainsFunc(stops, func(stop os.FileInfo) bool { return os.SameFile(stop, info) }) {
			break
		}
		if _, err := os.Lstat(filepath.Join(directory, "go.mod")); err == nil {
			module = true
		}
		if _, err := os.Lstat(filepath.Join(directory, ".git")); err == nil && module &&
			!slices.ContainsFunc(v.policy.ModuleRoots, func(root string) bool { return withinPhysical(directory, root) }) {
			return contract.NewOtherRepositoryError(v.policy.Identity, directory)
		}
	}
	return nil
}

func (v *validator) fileInfos(roots []string) ([]os.FileInfo, error) {
	infos := make([]os.FileInfo, 0, len(roots))
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			return nil, v.failure(contract.CodeUnavailableRoot, err)
		}
		infos = append(infos, info)
	}
	return infos, nil
}

// sameCheckout refuses a path in a linked worktree below the checkout. Coding
// agents add and remove such worktrees all the time. Those in a hidden
// directory are not among the excluded roots, so that they do not replace the
// context of the checkout around them.
func (v *validator) sameCheckout(path, resolved string, roots []string) error {
	if entry, observed := v.observedFile(path, resolved); observed && !entry.NotListed() {
		return nil
	}
	stops, err := v.fileInfos(roots)
	if err != nil {
		return err
	}
	// The original ancestry counts too, as for an excluded root.
	for _, start := range slices.Compact([]string{resolved, filepath.Clean(path)}) {
		for directory := start; ; directory = filepath.Dir(directory) {
			if info, err := os.Stat(directory); err == nil && slices.ContainsFunc(stops, func(stop os.FileInfo) bool { return os.SameFile(stop, info) }) ||
				filepath.Dir(directory) == directory {
				break
			}
			linked, err := watch.LinkedWorktree(directory)
			if err != nil {
				return v.failure(contract.CodePermissionDenied, err)
			}
			if linked {
				return contract.NewNotListedError(v.policy.Identity, nil)
			}
		}
	}
	return nil
}

// listed refuses a path in a directory that the inventory leaves out. The
// inventory can still hold the path under another name, through a link.
func (v *validator) listed(path, resolved string) error {
	if entry, observed := v.observedFile(path, resolved); observed && !entry.NotListed() {
		return nil
	}
	names := []string{filepath.Clean(path), resolved}
	for _, root := range v.policy.ReadRoots {
		physical, ok := v.capturedRoot(root)
		if !ok || !watch.Within(physical, resolved) {
			continue
		}
		if relative, err := filepath.Rel(physical, resolved); err == nil {
			names = append(names, filepath.Join(root, relative))
		}
	}
	if slices.ContainsFunc(names, v.policy.Snapshot.LeavesOut) {
		return contract.NewNotListedError(v.policy.Identity, nil)
	}
	return nil
}

// linkedFile is an inventoried link whose target lies outside the read roots.
type linkedFile struct {
	path   string // Physical path of the link itself, below a read root.
	key    string // Name of the link in the inventory.
	target string
}

func (v *validator) linkedFile(path string) (linkedFile, bool) {
	if !v.policy.Snapshot.HasAliases {
		return linkedFile{}, false
	}
	parent, err := canonical(filepath.Dir(path))
	if err != nil {
		return linkedFile{}, false
	}
	physical := filepath.Join(parent, filepath.Base(path))
	for _, root := range v.policy.ReadRoots {
		identity, ok := v.policy.Snapshot.Roots[filepath.Clean(root)]
		if !ok || !watch.Within(identity.Physical, physical) {
			continue
		}
		relative, err := filepath.Rel(identity.Physical, physical)
		if err != nil {
			continue
		}
		// The inventory keeps the spelling of its root.
		key := filepath.Join(root, relative)
		if target, ok := v.policy.Snapshot.LinkedFile(key); ok {
			return linkedFile{path: physical, key: key, target: target}, true
		}
	}
	return linkedFile{}, false
}

// Filesystem identity closes the case-alias gap on case-insensitive volumes.
// EvalSymlinks alone does not promise canonical spelling for every component.
// gitControlled reports whether path below root has a .git component.
// Windows ignores trailing dots and spaces in a name and reads a colon as the
// start of a stream name, so ".git." and ".git::$INDEX_ALLOCATION" also name
// the Git directory there. Case is ignored on every platform.
func gitControlled(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	for component := range strings.SplitSeq(relative, string(filepath.Separator)) {
		component, _, _ = strings.Cut(component, ":")
		if strings.EqualFold(strings.TrimRight(component, ". "), ".git") {
			return true
		}
	}
	return false
}

func withinPhysical(root, path string) bool {
	if watch.Within(root, path) {
		return true
	}
	rootInfo, err := directoryInfo(root)
	if err != nil {
		return false
	}
	for {
		if info, err := directoryInfo(path); err == nil && os.SameFile(rootInfo, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func directoryInfo(path string) (fs.FileInfo, error) {
	root, err := safefs.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	info, statErr := root.Stat(".")
	return info, errors.Join(statErr, root.Close())
}

func (v *validator) capturedRoot(path string) (string, bool) {
	if identity, ok := v.policy.Snapshot.Roots[filepath.Clean(path)]; ok {
		return identity.Physical, true
	}
	for logical, identity := range v.policy.Snapshot.Roots {
		if watch.Within(identity.Physical, path) {
			return filepath.Clean(path), true
		}
		if watch.Within(logical, path) {
			relative, err := filepath.Rel(logical, path)
			if err == nil {
				return filepath.Join(identity.Physical, relative), true
			}
		}
	}
	return "", false
}

func (v *validator) openRoot(path string) (*os.Root, string, error) {
	return v.openRootWithin(path, v.policy.EditRoots)
}

func (v *validator) openRootWithin(path string, roots []string) (*os.Root, string, error) {
	for _, logical := range roots {
		identity, ok := v.policy.Snapshot.Roots[filepath.Clean(logical)]
		if !ok || !watch.Within(identity.Physical, path) {
			continue
		}
		root, err := safefs.OpenRoot(identity.Physical)
		if err != nil {
			return nil, "", v.failure(contract.CodeNotReady, err)
		}
		info, err := root.Stat(".")
		if err != nil || !os.SameFile(identity.Info, info) {
			return nil, "", v.failure(contract.CodeNotReady, errors.Join(err, root.Close()))
		}
		name, err := filepath.Rel(identity.Physical, path)
		if err != nil {
			return nil, "", errors.Join(err, root.Close())
		}
		return root, name, nil
	}
	return nil, "", v.failure(contract.CodePermissionDenied, nil)
}

func (v *validator) uri(value string, edit bool) (string, error) {
	path, err := watch.URIPath(value)
	if edit {
		path, err = v.editURIPath(value)
	}
	if err != nil {
		return "", err
	}
	return v.target(path, edit)
}

// editURIPath returns the path of a URI that an edit or resource operation
// names. The validator cleans "." and ".." segments lexically, but the editor
// that applies the edit resolves them through symbolic links, so the two could
// name different files. Such a URI is refused.
func (v *validator) editURIPath(value string) (string, error) {
	if u, err := url.Parse(value); err == nil {
		for segment := range strings.FieldsFuncSeq(u.Path, func(r rune) bool { return r == '/' || r == '\\' }) {
			if segment == "." || segment == ".." {
				return "", v.failure(contract.CodeInvalidConfiguration, nil)
			}
		}
	}
	return watch.URIPath(value)
}

func (v *validator) disk(ctx context.Context, path string, mayBeMissing bool) ([]byte, error) {
	return v.diskFile(ctx, path, mayBeMissing, false)
}

func (v *validator) diskFile(ctx context.Context, path string, mayBeMissing, namedEntry bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, v.failure(contract.CodeCancelled, err)
	}
	resolved := path
	if !namedEntry {
		var err error
		resolved, err = v.target(path, true)
		if err != nil {
			return nil, err
		}
	}
	uri := watch.PathURI(resolved)
	if previous, found := v.aliases[resolved]; found && previous != filepath.Clean(path) {
		return nil, v.failure(contract.CodeConflict, nil)
	}
	v.aliases[resolved] = filepath.Clean(path)
	if len(v.preconditions) >= v.policy.MaxFiles {
		if _, found := v.preconditions[uri]; !found {
			return nil, v.failure(contract.CodeResourceExhausted, nil)
		}
	}
	if err := v.listed(path, resolved); err != nil {
		return nil, err
	}
	expected, exists := v.observedFile(path, resolved)
	root, name, err := v.openRoot(resolved)
	if err != nil {
		return nil, err
	}
	content, after, err := safefs.ReadFile(ctx, root, name, int64(v.policy.MaxBytes))
	closeErr := root.Close()
	if errors.Is(err, os.ErrNotExist) && mayBeMissing && !exists {
		if closeErr != nil {
			return nil, v.failure(contract.CodeNotReady, closeErr)
		}
		v.preconditions[uri] = Precondition{URI: uri}
		return nil, nil
	}
	if err := errors.Join(err, closeErr); err != nil {
		if errors.Is(err, safefs.ErrTooLarge) {
			return nil, v.failure(contract.CodeResourceExhausted, err)
		}
		return nil, v.failure(contract.CodeNotReady, err)
	}
	if !exists || expected.Mode.IsDir() {
		return nil, v.failure(contract.CodeNotReady, nil)
	}
	digest := sha256.Sum256(content)
	if !expected.MatchesContent(content) || after.Size() != expected.Size || !after.ModTime().Equal(expected.Modified) {
		return nil, v.failure(contract.CodeNotReady, nil)
	}
	v.preconditions[uri] = Precondition{URI: uri, Exists: true, SHA256: hex.EncodeToString(digest[:])}
	return content, nil
}

// Resource operations refer to a directory entry, not the referent of its last
// component. Resolve and check the parent, then inspect that entry without
// following it. Symlink and directory resource operations are unsupported.
func (v *validator) resourceTarget(uri string) (string, error) {
	path, err := v.editURIPath(uri)
	if err != nil {
		return "", err
	}
	parent, err := v.target(filepath.Dir(path), true)
	if err != nil {
		return "", err
	}
	root, relative, err := v.openRoot(parent)
	if err != nil {
		return "", err
	}
	directory, _, openErr := safefs.OpenDirectory(root, relative)
	closeErr := root.Close()
	if err := errors.Join(openErr, closeErr); err != nil {
		if directory != nil {
			err = errors.Join(err, directory.Close())
		}
		return "", v.failure(contract.CodeNotReady, err)
	}
	name := filepath.Base(path)
	info, statErr := directory.Lstat(name)
	closeErr = directory.Close()
	if closeErr != nil {
		return "", v.failure(contract.CodeNotReady, closeErr)
	}
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", v.failure(contract.CodeNotReady, statErr)
	}
	if statErr == nil && !info.Mode().IsRegular() {
		return "", v.failure(contract.CodeUnsupportedBackend, nil)
	}
	resolved := filepath.Join(parent, name)
	// The final absent name may itself be a mandatory excluded checkout root.
	// Parent containment alone does not authorize creating that directory entry.
	if _, err := v.target(resolved, true); err != nil {
		return "", err
	}
	return resolved, nil
}

func (v *validator) proposal() *Proposal {
	proposal := &Proposal{Identity: v.policy.Identity, ProfileKey: v.policy.ProfileKey, OriginClient: v.policy.OriginClient, DiskRevision: v.policy.DiskRevision, Preconditions: make([]Precondition, 0, len(v.preconditions))}
	for _, precondition := range v.preconditions {
		proposal.Preconditions = append(proposal.Preconditions, precondition)
	}
	slices.SortFunc(proposal.Preconditions, func(a, b Precondition) int { return strings.Compare(a.URI, b.URI) })
	return proposal
}
