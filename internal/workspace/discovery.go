package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

var errIncarnationUnavailable = errors.New("filesystem does not expose a stable checkout incarnation; use a filesystem with birth-time support")

// ParseWorktrees parses Git's NUL-delimited machine format without quoting or
// trimming path characters. Locked/prunable records are descriptive only.
func ParseWorktrees(data []byte) ([]Checkout, error) {
	if len(data) == 0 || len(data) > commandLimit || data[len(data)-1] != 0 {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	var result []Checkout
	var record *Checkout
	// Remove the delimiter, not its preceding record-terminating empty field.
	// SplitSeq's synthetic trailing field must not accept a truncated record.
	for field := range bytes.SplitSeq(data[:len(data)-1], []byte{0}) {
		if len(field) == 0 {
			if record != nil {
				result = append(result, *record)
				record = nil
			}
			continue
		}
		key, value, _ := strings.Cut(string(field), " ")
		if key == "worktree" {
			if record != nil || value == "" || !filepath.IsAbs(value) {
				return nil, failure(contract.CodeInvalidConfiguration, nil)
			}
			record = &Checkout{Root: value, OriginalRoot: value}
			continue
		}
		if record == nil {
			return nil, failure(contract.CodeInvalidConfiguration, nil)
		}
		switch key {
		case "HEAD":
			record.HEAD = value
		case "branch":
			record.Branch = value
		case "detached":
			record.Detached = true
		case "bare":
			record.Bare = true
		case "locked":
			record.Locked, record.LockReason = true, value
		case "prunable":
			record.Prunable, record.PruneReason = true, value
		}
	}
	if record != nil || len(result) == 0 || len(result) > 4096 {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	return result, nil
}

// Discover observes Git metadata only. No operation creates, repairs, prunes,
// moves, or checks out worktrees, and failure never erases registration intent.
func (r *Resolver) Discover(ctx context.Context, p project.Project) ([]Checkout, error) {
	return r.discover(ctx, p, checkoutScope{})
}

// DiscoverContaining returns the available checkouts containing the canonical
// target. Routing considers every containing checkout when selecting a project.
func (r *Resolver) DiscoverContaining(ctx context.Context, p project.Project, target string) ([]Checkout, error) {
	checkouts, err := r.discover(ctx, p, checkoutScope{target: target})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(checkouts, func(checkout Checkout) bool {
		return !checkout.Available || checkout.Bare || !Contains(checkout.Root, target)
	}), nil
}

// RoutingRoots lists the physical roots that may serve a session. A routing
// check needs every ancestor, while checkout resolution needs the deepest
// ancestor and its descendants. Never infer one list from the other.
func (r *Resolver) RoutingRoots(ctx context.Context, p project.Project, target, profile string) ([]string, error) {
	if profile == "" {
		profile = p.DefaultProfile
	}
	configured := p.Profiles[profile]
	reuse := p.Discovery == "git" && configured.CGO == "0" && configured.GOWORK == "off"
	var found []Checkout
	if reuse {
		found, _ = r.cachedGitContaining(ctx, p, target)
	}
	if found == nil {
		var err error
		found, err = r.DiscoverContaining(ctx, p, target)
		if err != nil {
			return nil, err
		}
		// Prime only a direct, unambiguous checkout. Capture itself compares
		// the projected exclusion boundaries with the list returned by Git.
		if reuse && len(found) == 1 && found[0].Root == target && found[0].GitDirectory != "" {
			r.captureGitEvidence(ctx, p, target, found)
		}
	}
	roots := make([]string, len(found))
	for i := range found {
		roots[i] = found[i].Root
	}
	return roots, nil
}

type checkoutScope struct {
	target        string
	includeNested bool // Resolution also needs the selected checkout's exclusion boundaries.
	warmBinding   bool // Only retained bindings can use the combined Git setup and roster probe.
}

// boundary reports whether a checkout is in the list only because it limits
// the selected one. Resolution uses nothing but the path of a boundary, so its
// Git membership is not checked. Coding agents keep dozens of worktrees below
// one checkout, and a Git process for each of them would take a second.
func (s checkoutScope) boundary(selected *Checkout, checkout Checkout) bool {
	return s.includeNested && selected != nil && checkout.Root != selected.Root
}

func (r *Resolver) discover(ctx context.Context, p project.Project, scope checkoutScope) ([]Checkout, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	root := p.ResolvedRoot
	if root == "" {
		var err error
		root, err = project.CanonicalPath(p.Root)
		if err != nil {
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return []Checkout{{ID: "w-" + hashStrings(p.ID, root)[:32], Root: root, OriginalRoot: p.Root, Available: false, Generation: 1}}, nil
	}
	if p.Discovery == "none" {
		checkout, err := physicalCheckout(p.ID, Checkout{Root: root, OriginalRoot: p.Root}, "")
		return []Checkout{checkout}, err
	}
	environment := r.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil {
		return nil, failure(contract.CodeInvalidConfiguration, err)
	}
	gitEnv := environmentList(environment)
	if scope.warmBinding && runtime.GOOS == "darwin" && git == "/usr/bin/git" && !r.gitSetupUnavailable.Load() {
		roster, common, err := r.mainCheckoutRoster(ctx, git, root, gitEnv)
		if err != nil {
			return nil, failure(contract.CodeBackendFailure, err)
		}
		if roster != nil {
			return r.checkoutsFromRoster(ctx, p, scope, git, gitEnv, common, roster)
		}
	}
	common, err := r.command(ctx, git, root, gitEnv, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, failure(contract.CodeBackendFailure, err)
		}
		// An explicitly absent Git marker is a normal Git-less Go directory.
		for current := root; ; current = filepath.Dir(current) {
			if _, markerErr := os.Lstat(filepath.Join(current, ".git")); markerErr == nil {
				return nil, failure(contract.CodeUnavailableRoot, err)
			} else if !errors.Is(markerErr, os.ErrNotExist) {
				return nil, failure(contract.CodeUnavailableRoot, markerErr)
			}
			if filepath.Dir(current) == current {
				break
			}
		}
		checkout, physicalErr := physicalCheckout(p.ID, Checkout{Root: root, OriginalRoot: p.Root}, "")
		return []Checkout{checkout}, physicalErr
	}
	commonPath := strings.TrimSuffix(string(common), "\n")
	if !filepath.IsAbs(commonPath) {
		return nil, failure(contract.CodeInvalidConfiguration, nil)
	}
	commonPath, err = project.CanonicalPath(commonPath)
	if err != nil {
		return nil, failure(contract.CodeUnavailableRoot, err)
	}
	data, err := r.command(ctx, git, root, gitEnv, []string{"worktree", "list", "--porcelain", "-z"})
	if err != nil {
		return nil, failure(contract.CodeBackendFailure, err)
	}
	return r.checkoutsFromRoster(ctx, p, scope, git, gitEnv, commonPath, data)
}

// mainCheckoutRoster asks Git to identify the repository it actually used to
// produce its roster. Only an ordinary primary checkout has this exact setup.
// Pin the physical common directory before enumeration, as in discover, and
// recheck its identity afterward. Membership is still checked after the list.
func (r *Resolver) mainCheckoutRoster(ctx context.Context, git, root string, gitEnv []string) ([]byte, string, error) {
	if strings.ContainsAny(root, "\\\r\n") {
		return nil, "", nil
	}
	common := filepath.Join(root, ".git")
	before, err := os.Lstat(common)
	if err != nil || !before.IsDir() {
		return nil, "", nil
	}
	canonical, err := project.CanonicalPath(common)
	if err != nil || canonical != common {
		return nil, "", nil
	}

	// Git writes only its setup fields to the existing stdout descriptor.
	// Diagnostics keep their normal stderr channel and bound in runCommand.
	probeEnv := append(slices.Clone(gitEnv), "GIT_TRACE_BARE=1", "GIT_TRACE_SETUP=/dev/fd/1")
	output, err := r.command(ctx, git, root, probeEnv, []string{"worktree", "list", "--porcelain", "-z"})
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, "", err
	}
	if err != nil {
		return nil, "", nil
	}
	if !bytes.HasPrefix(output, []byte("setup: git_dir: ")) && bytes.Contains(output, []byte("worktree ")) {
		// Sandboxes can deny opening the trace destination, and older Git can
		// omit setup output. Avoid another speculative child on later calls.
		r.gitSetupUnavailable.Store(true)
		return nil, "", nil
	}
	prefix := "setup: git_dir: .git\nsetup: git_common_dir: .git\nsetup: worktree: " + root + "\nsetup: cwd: " + root + "\nsetup: prefix: (null)\n"
	roster, ok := bytes.CutPrefix(output, []byte(prefix))
	if !ok || !bytes.HasPrefix(roster, []byte("worktree ")) {
		return nil, "", nil
	}
	after, err := os.Lstat(common)
	if err != nil || !after.IsDir() || !os.SameFile(before, after) {
		return nil, "", nil
	}
	return roster, common, nil
}

func (r *Resolver) checkoutsFromRoster(ctx context.Context, p project.Project, scope checkoutScope, git string, gitEnv []string, commonPath string, data []byte) ([]Checkout, error) {
	checkouts, err := ParseWorktrees(data)
	if err != nil {
		return nil, err
	}
	if scope.target != "" {
		checkouts, err = scopeCheckouts(checkouts, scope)
		if err != nil {
			return nil, err
		}
	}
	var selected *Checkout
	if scope.includeNested {
		if found := deepestCheckout(checkouts, scope.target); found != nil {
			selected = new(*found)
		}
	}
	for i := range checkouts {
		entry := &checkouts[i]
		observed := *entry
		observed.Root = entry.OriginalRoot
		if !entry.Bare && !scope.boundary(selected, *entry) {
			gitDirectory, err := r.checkoutMembership(ctx, git, observed.Root, commonPath, gitEnv)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, failure(contract.CodeBackendFailure, err)
			}
			if err == nil {
				observed.GitDirectory = gitDirectory
			}
		}
		physical, err := physicalCheckout(p.ID, observed, commonPath)
		if err != nil {
			return nil, err
		}
		if scope.target != "" && physical.Root != entry.Root {
			return nil, failure(contract.CodeNotReady, errors.New("listed checkout path changed during resolution"))
		}
		*entry = physical
	}
	return checkouts, nil
}

func scopeCheckouts(checkouts []Checkout, scope checkoutScope) ([]Checkout, error) {
	// Canonicalize every record before comparing scope. A listed alias can
	// point inside the selected checkout, and missing nested roots are still
	// physical exclusion boundaries as long as Git lists them.
	for i := range checkouts {
		root, err := project.CanonicalPath(checkouts[i].Root)
		if err != nil {
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
		checkouts[i].Root = root
	}
	if !scope.includeNested {
		return slices.DeleteFunc(checkouts, func(checkout Checkout) bool {
			return checkout.Bare || !Contains(checkout.Root, scope.target)
		}), nil
	}
	selected := deepestCheckout(checkouts, scope.target)
	if selected == nil {
		return nil, nil
	}
	root := selected.Root
	return slices.DeleteFunc(checkouts, func(checkout Checkout) bool {
		return !Contains(root, checkout.Root)
	}), nil
}

func deepestCheckout(checkouts []Checkout, target string) *Checkout {
	var selected *Checkout
	for i := range checkouts {
		candidate := &checkouts[i]
		if !candidate.Bare && Contains(candidate.Root, target) && (selected == nil || len(candidate.Root) > len(selected.Root)) {
			selected = candidate
		}
	}
	return selected
}

func (r *Resolver) checkoutMembership(ctx context.Context, git, root, common string, environment []string) (string, error) {
	root, err := project.CanonicalPath(root)
	if err != nil {
		return "", err
	}
	// Git does not escape newlines in these paths. A complete three-line
	// response proves its boundaries. Paths with embedded newlines use the
	// individual queries below. Both paths check the same physical identities.
	paths, err := r.command(ctx, git, root, environment, []string{"rev-parse", "--path-format=absolute",
		"--show-toplevel", "--git-common-dir", "--absolute-git-dir"})
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	if err == nil {
		parts := strings.SplitN(string(paths), "\n", 5)
		if len(parts) == 4 && parts[3] == "" && filepath.IsAbs(parts[0]) && filepath.IsAbs(parts[1]) && filepath.IsAbs(parts[2]) {
			if !sameCheckoutPath(parts[0], root) || !sameCheckoutPath(parts[1], common) {
				return "", errors.New("listed checkout no longer belongs to the registered repository")
			}
			return project.CanonicalPath(parts[2])
		}
	}
	for _, query := range []struct{ flag, expected string }{{"--show-toplevel", root}, {"--git-common-dir", common}} {
		data, err := r.command(ctx, git, root, environment, []string{"rev-parse", "--path-format=absolute", query.flag})
		if err != nil {
			return "", err
		}
		if !sameCheckoutPath(strings.TrimSuffix(string(data), "\n"), query.expected) {
			return "", errors.New("listed checkout no longer belongs to the registered repository")
		}
	}
	data, err := r.command(ctx, git, root, environment, []string{"rev-parse", "--absolute-git-dir"})
	if err != nil {
		return "", err
	}
	return project.CanonicalPath(strings.TrimSuffix(string(data), "\n"))
}

func sameCheckoutPath(raw, expected string) bool {
	path, err := project.CanonicalPath(raw)
	return err == nil && Contains(path, expected) && Contains(expected, path)
}

func physicalCheckout(projectID string, checkout Checkout, common string) (Checkout, error) {
	canonical, err := project.CanonicalPath(checkout.Root)
	if err != nil {
		return Checkout{}, failure(contract.CodeUnavailableRoot, err)
	}
	checkout.Root = canonical
	checkout.RepositoryID = "r-" + hashStrings(projectID, common)[:32]
	checkout.ID = "w-" + hashStrings(projectID, canonical)[:32]
	checkout.Generation = 1
	if checkout.Bare {
		checkout.UnavailableReason = "bare_repository"
		return checkout, nil
	}
	if common != "" && checkout.GitDirectory == "" {
		checkout.UnavailableReason = "git_membership_unverified"
		return checkout, nil
	}
	rootToken, err := incarnation(canonical)
	if err != nil {
		checkout.UnavailableReason = "root_unavailable"
		if errors.Is(err, errIncarnationUnavailable) {
			checkout.UnavailableReason = "stable_incarnation_unavailable"
		}
		return checkout, nil
	}
	metadataToken := ""
	if checkout.GitDirectory != "" {
		checkout.GitDirectory, err = project.CanonicalPath(checkout.GitDirectory)
		if err != nil {
			return Checkout{}, failure(contract.CodeUnavailableRoot, err)
		}
		metadataToken, err = incarnation(checkout.GitDirectory)
		if err != nil {
			checkout.UnavailableReason = "git_metadata_unavailable"
			if errors.Is(err, errIncarnationUnavailable) {
				checkout.UnavailableReason = "stable_incarnation_unavailable"
			}
			return checkout, nil
		}
	}
	checkout.Available = true
	checkout.ID = "w-" + hashStrings(projectID, rootToken, metadataToken)[:32]
	generation := sha256.Sum256([]byte(checkout.ID + "\x00" + canonical))
	checkout.Generation = binary.BigEndian.Uint64(generation[:8])
	if checkout.Generation == 0 {
		checkout.Generation = 1
	}
	return checkout, nil
}
