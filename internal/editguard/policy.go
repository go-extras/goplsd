// Package editguard validates proposals without applying edits. Readable Go
// dependencies do not confer write permission, and every returned proposal
// retains the context and content preconditions against which it was checked.
package editguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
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
// tools. A new tool requires a new audit rather than inheriting permission.
// The returned map is a copy so callers cannot change the policy.
func NativeAudit() map[string]Effect {
	return map[string]Effect{
		"go_workspace": ReadOnly, "go_package_api": ReadOnly,
		"go_search": ReadOnly, "go_symbol_references": ReadOnly,
		"go_file_context": ReadOnly, "go_context": ReadOnly,
		"go_file_metadata": ReadOnly, "go_references": ReadOnly,
		"go_diagnostics": ProposalOnly, "go_file_diagnostics": ProposalOnly,
		"go_rename_symbol": ProposalOnly, "go_vulncheck": DeniedSubprocess,
	}
}

func Classify(name string) (Effect, error) {
	effect, found := NativeAudit()[name]
	if !found {
		return "", contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
	}
	if effect == DeniedSubprocess {
		return effect, contract.NewError(contract.CodePermissionDenied, contract.Identity{}, nil)
	}
	return effect, nil
}

type Policy struct {
	Identity      contract.Identity
	ProfileKey    string
	OriginClient  string
	DiskRevision  string
	ReadRoots     []string
	EditRoots     []string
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

// target checks logical ancestry and physical boundaries. The selected root may
// appear through an ancestor alias (such as /var on macOS), but the resolved
// target must remain inside that root. Missing destinations resolve through the
// nearest existing ancestor so a symlinked parent cannot escape.
func (v *validator) target(path string, edit bool) (string, error) {
	resolved, err := canonical(path)
	if err != nil {
		return "", v.failure(contract.CodePermissionDenied, err)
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
		if (watch.Within(root, path) || withinPhysical(physical, path)) && watch.Within(physical, resolved) {
			allowed = true
		}
	}
	if !allowed {
		return "", v.failure(contract.CodePermissionDenied, nil)
	}
	for _, excluded := range v.policy.ExcludedRoots {
		physical, err := canonical(excluded)
		if err != nil {
			return "", v.failure(contract.CodeUnavailableRoot, err)
		}
		// Check the original ancestry too: an excluded checkout can contain a
		// symlink back into the selected root, including through an outer alias.
		if watch.Within(excluded, path) || withinPhysical(physical, path) || withinPhysical(physical, resolved) {
			return "", v.failure(contract.CodePermissionDenied, nil)
		}
	}
	return resolved, nil
}

// Filesystem identity closes the case-alias gap on case-insensitive volumes.
// EvalSymlinks alone does not promise canonical spelling for every component.
func withinPhysical(root, path string) bool {
	if watch.Within(root, path) {
		return true
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(rootInfo, info) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

func (v *validator) uri(value string, edit bool) (string, error) {
	path, err := watch.URIPath(value)
	if err != nil {
		return "", err
	}
	return v.target(path, edit)
}

func (v *validator) disk(ctx context.Context, path string, mayBeMissing bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, v.failure(contract.CodeCancelled, err)
	}
	resolved, err := v.target(path, true)
	if err != nil {
		return nil, err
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
	expected, exists := v.policy.Snapshot.Entries[filepath.Clean(path)]
	if !exists {
		expected, exists = v.policy.Snapshot.Entries[resolved]
	}
	if !exists {
		// Inventory keys preserve logical aliases; URI normalization may already
		// have resolved one. Map a physical path back through the captured roots.
		for _, root := range v.policy.ReadRoots {
			physical, err := canonical(root)
			if err != nil || !watch.Within(physical, resolved) {
				continue
			}
			relative, err := filepath.Rel(physical, resolved)
			if err != nil {
				continue
			}
			if candidate, found := v.policy.Snapshot.Entries[filepath.Join(root, relative)]; found {
				expected, exists = candidate, true
				break
			}
		}
	}
	info, err := os.Stat(resolved)
	if errors.Is(err, os.ErrNotExist) && mayBeMissing && !exists {
		v.preconditions[uri] = Precondition{URI: uri}
		return nil, nil
	}
	if err != nil {
		return nil, v.failure(contract.CodeNotReady, err)
	}
	if !exists || !info.Mode().IsRegular() || expected.Mode.IsDir() {
		return nil, v.failure(contract.CodeNotReady, nil)
	}
	if info.Size() > int64(v.policy.MaxBytes) {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	// #nosec G304 -- Both path forms are restricted to explicit edit roots; the bounded read verifies the captured revision.
	file, err := os.Open(resolved)
	if err != nil {
		return nil, v.failure(contract.CodeNotReady, err)
	}
	content, readErr := io.ReadAll(io.LimitReader(file, int64(v.policy.MaxBytes)+1))
	after, statErr := file.Stat()
	closeErr := file.Close()
	if err := errors.Join(readErr, statErr, closeErr); err != nil {
		return nil, v.failure(contract.CodeNotReady, err)
	}
	if len(content) > v.policy.MaxBytes {
		return nil, v.failure(contract.CodeResourceExhausted, nil)
	}
	digest := sha256.Sum256(content)
	if !os.SameFile(info, after) || digest != expected.Digest || after.Size() != expected.Size || !after.ModTime().Equal(expected.Modified) {
		return nil, v.failure(contract.CodeNotReady, nil)
	}
	v.preconditions[uri] = Precondition{URI: uri, Exists: true, SHA256: hex.EncodeToString(digest[:])}
	return content, nil
}

func (v *validator) proposal() *Proposal {
	proposal := &Proposal{Identity: v.policy.Identity, ProfileKey: v.policy.ProfileKey, OriginClient: v.policy.OriginClient, DiskRevision: v.policy.DiskRevision, Preconditions: make([]Precondition, 0, len(v.preconditions))}
	for _, precondition := range v.preconditions {
		proposal.Preconditions = append(proposal.Preconditions, precondition)
	}
	slices.SortFunc(proposal.Preconditions, func(a, b Precondition) int { return strings.Compare(a.URI, b.URI) })
	return proposal
}

// ValidateArguments confines file selectors before dispatch. Type and schema
// errors remain native errors; this layer only rejects valid paths escaping the
// selected context. A rename's starting file must itself be editable.
func ValidateArguments(policy Policy, name string, arguments any) error {
	if _, err := Classify(name); err != nil {
		return err
	}
	v, err := newValidator(policy)
	if err != nil {
		return err
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return v.failure(contract.CodeInvalidConfiguration, err)
	}
	if len(data) > policy.MaxBytes {
		return v.failure(contract.CodeResourceExhausted, nil)
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(data, &args); err != nil {
		return nil
	}
	if raw, exists := args["file"]; exists {
		var file string
		if err := json.Unmarshal(raw, &file); err == nil {
			if _, err := v.target(file, name == "go_rename_symbol"); err != nil {
				return err
			}
		}
	}
	if raw, exists := args["files"]; exists {
		var files []string
		if err := json.Unmarshal(raw, &files); err == nil {
			if len(files) > policy.MaxFiles {
				return v.failure(contract.CodeResourceExhausted, nil)
			}
			for _, file := range files {
				if _, err := v.target(file, false); err != nil {
					return err
				}
			}
		}
	}
	if raw, exists := args["dir"]; exists {
		var directory string
		if err := json.Unmarshal(raw, &directory); err == nil && directory != "" {
			if strings.HasPrefix(directory, "file:") {
				if _, err := v.uri(directory, false); err != nil {
					return err
				}
			} else if _, err := v.target(directory, false); err != nil {
				return err
			}
		}
	}
	if raw, exists := args["location"]; exists {
		var location struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(raw, &location); err == nil && location.URI != "" {
			if _, err := v.uri(location.URI, false); err != nil {
				return err
			}
		}
	}
	return nil
}
