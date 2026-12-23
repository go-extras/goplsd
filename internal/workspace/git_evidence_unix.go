//go:build darwin || linux

package workspace

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

const (
	gitMetadataLimit = 64 << 10
	gitConfigLimit   = 256 << 10
	gitWorktreeLimit = 1024
	gitEvidenceLimit = 128
	gitModTimeCutoff = 2 * time.Second
	// A layout without a proof is examined again after this time. Each
	// examination starts Git, so it must not be part of every request.
	gitRefusalPeriod = time.Minute
)

// gitEvidence is an immutable proof that the narrow in-process worktree reader
// describes the same ordinary repository layout that Git accepted during
// attachment. Unsupported layouts and any changed proof use Git again.
type gitEvidence struct {
	projectID      string
	registeredRoot string // In the primary checkout, often its root directory.
	repositoryRoot string
	common         string
	config         []gitFileProof
	absent         []string
	xcodeSelection gitLinkProof
	gitPath        string
	systemGit      os.FileInfo
	mu             sync.RWMutex
	bindings       map[string]*gitBindingProof
}

type gitEvidenceCacheEntry struct {
	ready   chan struct{}
	proof   *gitEvidence
	refused time.Time // When a layout without a proof was last examined.
}

type gitBindingProof struct {
	target      string
	checkouts   []Checkout
	files       []gitFileProof
	absent      []string
	directories []gitDirectoryProof
	topology    gitTopologyProof
}

type gitDirectoryProof struct {
	path string
	info os.FileInfo
}

type gitTopologyProof struct {
	registry string
	absent   bool
	names    []string
	links    []gitFileProof
}

type gitFileProof struct {
	path     string
	content  []byte
	modified time.Time
	length   int64
}

type gitLinkProof struct {
	path, target string
	modified     time.Time
	length       int64
	absent       bool
}

func (r *Resolver) captureGitEvidence(ctx context.Context, p project.Project, target string, expected []Checkout) *gitEvidence {
	environment := r.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil || git != "/usr/bin/git" || p.ResolvedRoot == "" {
		return nil
	}
	key := p.ID + "\x00" + p.ResolvedRoot
	return r.cachedGitEvidence(ctx, key, func() *gitEvidence {
		return r.captureGitEvidenceUncached(ctx, p, target, expected, environment, git)
	})
}

func (r *Resolver) cachedGitEvidence(ctx context.Context, key string, capture func() *gitEvidence) *gitEvidence {
	for {
		r.gitEvidenceMu.Lock()
		entry := r.gitEvidence[key]
		if entry == nil {
			if len(r.gitEvidence) >= gitEvidenceLimit {
				r.gitEvidenceMu.Unlock()
				return capture()
			}
			if r.gitEvidence == nil {
				r.gitEvidence = make(map[string]*gitEvidenceCacheEntry)
			}
			entry = &gitEvidenceCacheEntry{ready: make(chan struct{})}
			r.gitEvidence[key] = entry
			r.gitEvidenceMu.Unlock()
			proof := capture()
			r.gitEvidenceMu.Lock()
			entry.proof, entry.refused = proof, time.Now()
			close(entry.ready)
			if proof == nil && ctx.Err() != nil {
				delete(r.gitEvidence, key)
			}
			r.gitEvidenceMu.Unlock()
			return proof
		}
		ready := entry.ready
		r.gitEvidenceMu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return nil
		}
		if entry.proof != nil && entry.proof.configMatches(ctx) {
			return entry.proof
		}
		if entry.proof == nil && time.Since(entry.refused) < gitRefusalPeriod {
			return nil
		}
		r.gitEvidenceMu.Lock()
		if r.gitEvidence[key] == entry {
			delete(r.gitEvidence, key)
		}
		r.gitEvidenceMu.Unlock()
	}
}

func (r *Resolver) cachedGitCheckouts(ctx context.Context, p project.Project, target string) ([]Checkout, bool) {
	return r.lookupGitEvidence(ctx, p).checkouts(ctx, p, target)
}

func (r *Resolver) cachedGitContaining(ctx context.Context, p project.Project, target string) ([]Checkout, bool) {
	e := r.lookupGitEvidence(ctx, p)
	if e == nil || p.ID != e.projectID || p.ResolvedRoot != e.registeredRoot || !e.configMatches(ctx) {
		return nil, false
	}
	scope := checkoutScope{target: target}
	first, ok := e.project(ctx, p, scope)
	if !ok || len(first) == 0 {
		return nil, false
	}
	second, ok := e.project(ctx, p, scope)
	if !ok || !sameRoutingCheckouts(first, second) || !e.configMatches(ctx) {
		return nil, false
	}
	return second, true
}

func (r *Resolver) lookupGitEvidence(ctx context.Context, p project.Project) *gitEvidence {
	key := p.ID + "\x00" + p.ResolvedRoot
	r.gitEvidenceMu.Lock()
	entry := r.gitEvidence[key]
	if entry == nil {
		r.gitEvidenceMu.Unlock()
		return nil
	}
	ready := entry.ready
	r.gitEvidenceMu.Unlock()
	select {
	case <-ready:
		return entry.proof
	case <-ctx.Done():
		return nil
	}
}

func (r *Resolver) captureGitEvidenceUncached(ctx context.Context, p project.Project, target string, expected []Checkout, environment map[string]string, git string) *gitEvidence {
	common, ok := commonGitDirectory(expected, target)
	repositoryRoot := filepath.Dir(common)
	if !ok || !Contains(repositoryRoot, p.ResolvedRoot) || !ownedDirectory(repositoryRoot) || !ownedDirectory(common) {
		return nil
	}
	var systemGit os.FileInfo
	if runtime.GOOS == "linux" {
		info, err := os.Lstat(git)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		systemGit = info
	}
	gitEnv := environmentList(environment)
	before, err := r.command(ctx, git, repositoryRoot, gitEnv, []string{"config", "-z", "--show-origin", "--show-scope", "--list"})
	if err != nil {
		return nil
	}
	origins, ok := gitConfigOrigins(repositoryRoot, environment["HOME"], before)
	if !ok {
		return nil
	}
	execData, err := r.command(ctx, git, repositoryRoot, gitEnv, []string{"--exec-path"})
	if err != nil {
		return nil
	}
	execPath := strings.TrimSuffix(string(execData), "\n")
	if !filepath.IsAbs(execPath) || filepath.Clean(execPath) != execPath {
		return nil
	}

	// Only use Linux installations whose system config locations are covered below.
	if runtime.GOOS == "linux" && execPath != "/usr/lib/git-core" && execPath != "/usr/libexec/git-core" {
		return nil
	}
	proof := &gitEvidence{gitPath: environment["PATH"], systemGit: systemGit, projectID: p.ID, registeredRoot: p.ResolvedRoot, repositoryRoot: repositoryRoot, common: common,
		bindings: make(map[string]*gitBindingProof)}
	proof.config, proof.absent, ok = captureGitConfigProofs(ctx, environment["HOME"], common, execPath, origins)
	if !ok {
		return nil
	}
	// Git looks for the repository from the registered directory upward.
	for directory := p.ResolvedRoot; directory != repositoryRoot; directory = filepath.Dir(directory) {
		proof.absent = append(proof.absent, filepath.Join(directory, ".git"))
	}
	if runtime.GOOS == "darwin" {
		proof.xcodeSelection, ok = captureGitLink("/var/db/xcode_select_link")
		if !ok {
			return nil
		}
	}
	scope := checkoutScope{target: target, includeNested: true}
	first, ok := proof.project(ctx, p, scope)
	if !ok || !sameRoutingCheckouts(first, expected) {
		return nil
	}
	second, ok := proof.project(ctx, p, scope)
	if !ok || !sameRoutingCheckouts(first, second) || !proof.configMatches(ctx) {
		return nil
	}
	binding, ok := captureGitBindingProof(ctx, common, target, second)
	if !ok {
		return nil
	}
	proof.bindings[target] = binding
	after, err := r.command(ctx, git, repositoryRoot, gitEnv, []string{"config", "-z", "--show-origin", "--show-scope", "--list"})
	if err != nil || !bytes.Equal(before, after) || ctx.Err() != nil {
		return nil
	}
	return proof
}

// commonGitDirectory returns the Git directory that the selected checkout
// shares with the primary one. It only knows the ordinary layout, in which the
// primary checkout holds it as ".git".
func commonGitDirectory(checkouts []Checkout, target string) (string, bool) {
	selected := deepestCheckout(checkouts, target)
	if selected == nil {
		return "", false
	}
	common := selected.GitDirectory
	if registry := filepath.Dir(common); filepath.Base(registry) == "worktrees" {
		common = filepath.Dir(registry)
	}
	return common, filepath.IsAbs(common) && filepath.Base(common) == ".git"
}

func (e *gitEvidence) checkouts(ctx context.Context, p project.Project, target string) ([]Checkout, bool) {
	if e == nil || p.ID != e.projectID || p.ResolvedRoot != e.registeredRoot || !e.configMatches(ctx) {
		return nil, false
	}
	e.mu.RLock()
	binding := e.bindings[target]
	e.mu.RUnlock()
	if binding != nil {
		if checkouts, ok := binding.matches(ctx, p, e.common); ok && e.configMatches(ctx) {
			return checkouts, true
		}
		// A branch was switched, or an agent added or removed a worktree.
		// Read the metadata again, as for a target without a binding.
		e.mu.Lock()
		if e.bindings[target] == binding {
			delete(e.bindings, target)
		}
		e.mu.Unlock()
	}
	scope := checkoutScope{target: target, includeNested: true}
	first, ok := e.project(ctx, p, scope)
	if !ok {
		return nil, false
	}
	second, ok := e.project(ctx, p, scope)
	if !ok || !sameRoutingCheckouts(first, second) || !e.configMatches(ctx) {
		return nil, false
	}
	binding, ok = captureGitBindingProof(ctx, e.common, target, second)
	if !ok {
		return nil, false
	}
	e.mu.Lock()
	if existing := e.bindings[target]; existing == nil {
		e.bindings[target] = binding
	} else {
		binding = existing
	}
	e.mu.Unlock()
	if checkouts, ok := binding.matches(ctx, p, e.common); ok && e.configMatches(ctx) {
		return checkouts, true
	}
	return nil, false
}

// ForgetRemovedRoots drops the worktree bindings of roots that no longer
// exist. Agents add and remove worktrees all day, and each binding would
// otherwise stay with its repository's proof. A binding is only a cache:
// a root that comes back is bound again.
func (r *Resolver) ForgetRemovedRoots() {
	r.gitEvidenceMu.Lock()
	proofs := make([]*gitEvidence, 0, len(r.gitEvidence))
	for _, entry := range r.gitEvidence {
		select {
		case <-entry.ready:
			if entry.proof != nil {
				proofs = append(proofs, entry.proof)
			}
		default:
		}
	}
	r.gitEvidenceMu.Unlock()
	for _, proof := range proofs {
		proof.forgetRemovedBindings()
	}
}

func (e *gitEvidence) forgetRemovedBindings() {
	e.mu.RLock()
	bindings := maps.Clone(e.bindings)
	e.mu.RUnlock()
	for target, binding := range bindings {
		if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
			e.mu.Lock()
			// A binding taken again after the check is kept.
			if e.bindings[target] == binding {
				delete(e.bindings, target)
			}
			e.mu.Unlock()
		}
	}
}

// gitConfigOrigins returns the files that a listing of the configuration comes
// from. It adds the files that a user's or the system's configuration includes,
// because Git also reads one of those that appears or changes later.
func gitConfigOrigins(directory, home string, data []byte) ([]string, bool) {
	fields := bytes.Split(data, []byte{0})
	if len(fields) < 4 || len(fields[len(fields)-1]) != 0 || (len(fields)-1)%3 != 0 {
		return nil, false
	}
	origins := make([]string, 0, (len(fields)-1)/3)
	for i := 0; i < len(fields)-1; i += 3 {
		scope, origin, entry := string(fields[i]), string(fields[i+1]), fields[i+2]
		key, value, found := bytes.Cut(entry, []byte{'\n'})
		if !found || len(key) == 0 || scope == "command" || !strings.HasPrefix(origin, "file:") {
			return nil, false
		}
		path := strings.TrimPrefix(origin, "file:")
		if !filepath.IsAbs(path) {
			path = filepath.Join(directory, path)
		}
		path = filepath.Clean(path)
		if !filepath.IsAbs(path) {
			return nil, false
		}
		origins = append(origins, path)
		name := strings.ToLower(string(key))
		switch {
		// Git takes the layout of a repository from its own file. An include
		// in a user's or the system's file, for example one with another
		// identity for some directories, cannot change it. With
		// extensions.worktreeConfig a config.worktree file can, and its
		// absence is part of the proof.
		case strings.HasPrefix(name, "include.") || strings.HasPrefix(name, "includeif."):
			included, ok := gitIncludePath(filepath.Dir(path), home, string(value))
			if !ok || scope != "global" && scope != "system" {
				return nil, false
			}
			origins = append(origins, included)
		case name == "core.worktree",
			name == "core.bare" && !strings.EqualFold(string(value), "false"):
			return nil, false
		}
	}
	slices.Sort(origins)
	return slices.Compact(origins), true
}

// gitIncludePath resolves the path of an include as Git does. It does not know
// the home directories of other users and the prefix of the Git installation.
func gitIncludePath(directory, home, path string) (string, bool) {
	switch relative, inHome := strings.CutPrefix(path, "~/"); {
	case inHome && filepath.IsAbs(home):
		path = filepath.Join(home, relative)
	case path == "" || inHome || strings.HasPrefix(path, "~") || strings.HasPrefix(path, "%("):
		return "", false
	case !filepath.IsAbs(path):
		path = filepath.Join(directory, path)
	}
	return filepath.Clean(path), true
}

func captureGitConfigProofs(ctx context.Context, home, common, execPath string, origins []string) ([]gitFileProof, []string, bool) {
	if home == "" || !filepath.IsAbs(home) {
		return nil, nil, false
	}
	prefix := filepath.Dir(filepath.Dir(execPath))
	candidates := append(slices.Clone(origins),
		filepath.Join(home, ".gitconfig"),
		filepath.Join(home, ".config", "git", "config"),
		filepath.Join(common, "config"),
		filepath.Join(common, "config.worktree"),
		filepath.Join(prefix, "etc", "gitconfig"),
		filepath.Join(prefix, "share", "git-core", "gitconfig"),
		"/etc/gitconfig",
	)
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	proofs := make([]gitFileProof, 0, len(candidates))
	absent := make([]string, 0, len(candidates))
	for _, path := range candidates {
		proof, missing, ok := captureGitFile(ctx, path)
		if !ok {
			return nil, nil, false
		}
		if missing {
			absent = append(absent, path)
		} else {
			proofs = append(proofs, proof)
		}
	}
	return proofs, absent, true
}

func captureGitFile(ctx context.Context, path string) (gitFileProof, bool, bool) {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return gitFileProof{}, true, true
	}
	if err != nil || !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 || before.Size() > gitConfigLimit {
		return gitFileProof{}, false, false
	}
	content, ok := readGitFile(ctx, path, gitConfigLimit)
	if !ok {
		return gitFileProof{}, false, false
	}
	after, afterErr := os.Lstat(path)
	if afterErr != nil || !after.Mode().IsRegular() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return gitFileProof{}, false, false
	}
	return gitFileProof{path: path, content: content, modified: before.ModTime(), length: before.Size()}, false, true
}

func (p gitFileProof) matches(ctx context.Context, now time.Time) bool {
	info, err := os.Lstat(p.path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != p.length || !info.ModTime().Equal(p.modified) {
		return false
	}
	if info.ModTime().After(now.Add(-gitModTimeCutoff)) {
		content, ok := readGitFile(ctx, p.path, gitConfigLimit)
		return ok && bytes.Equal(content, p.content)
	}
	return ctx.Err() == nil
}

func captureGitBindingProof(ctx context.Context, common, target string, checkouts []Checkout) (*gitBindingProof, bool) {
	proof := &gitBindingProof{target: target, checkouts: slices.Clone(checkouts)}
	addFile := func(path string) bool {
		file, missing, ok := captureGitFile(ctx, path)
		if !ok || missing {
			return false
		}
		proof.files = append(proof.files, file)
		return true
	}
	addDirectory := func(path string) bool {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ownedDirectory(path) {
			return false
		}
		proof.directories = append(proof.directories, gitDirectoryProof{path: path, info: info})
		return true
	}
	if !addDirectory(common) || !addDirectory(filepath.Join(common, "objects")) ||
		!addDirectory(filepath.Join(common, "refs")) || !addFile(filepath.Join(common, "HEAD")) {
		return nil, false
	}
	proof.absent = append(proof.absent, filepath.Join(common, "config.worktree"), filepath.Join(common, "commondir"))
	for _, checkout := range proof.checkouts {
		if checkout.GitDirectory == "" {
			continue // The topology proof covers the path of a boundary.
		}
		if checkout.GitDirectory == common {
			if !addDirectory(filepath.Join(checkout.Root, ".git")) {
				return nil, false
			}
			continue
		}
		admin := checkout.GitDirectory
		if !addDirectory(admin) || !addFile(filepath.Join(admin, "HEAD")) ||
			!addFile(filepath.Join(admin, "commondir")) || !addFile(filepath.Join(admin, "gitdir")) ||
			!addFile(filepath.Join(checkout.Root, ".git")) {
			return nil, false
		}
		proof.absent = append(proof.absent, filepath.Join(admin, "config.worktree"))
	}
	topology, ok := captureGitTopology(ctx, common)
	if !ok {
		return nil, false
	}
	proof.topology = topology
	return proof, ctx.Err() == nil
}

func captureGitTopology(ctx context.Context, common string) (gitTopologyProof, bool) {
	registry := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(registry)
	if errors.Is(err, os.ErrNotExist) {
		return gitTopologyProof{registry: registry, absent: true}, true
	}
	if err != nil || !ownedDirectory(registry) || len(entries) > gitWorktreeLimit {
		return gitTopologyProof{}, false
	}
	proof := gitTopologyProof{registry: registry}
	for _, entry := range entries {
		if !entry.IsDir() || ctx.Err() != nil {
			return gitTopologyProof{}, false
		}
		proof.names = append(proof.names, entry.Name())
		link, missing, ok := captureGitFile(ctx, filepath.Join(registry, entry.Name(), "gitdir"))
		if !ok || missing {
			return gitTopologyProof{}, false
		}
		proof.links = append(proof.links, link)
	}
	slices.Sort(proof.names)
	slices.SortFunc(proof.links, func(a, b gitFileProof) int { return strings.Compare(a.path, b.path) })
	return proof, true
}

func (p gitBindingProof) matches(ctx context.Context, registration project.Project, common string) ([]Checkout, bool) {
	now := time.Now()
	if p.target == "" || !p.topology.matches(ctx, now) {
		return nil, false
	}
	for _, path := range p.absent {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
	}
	for _, directory := range p.directories {
		info, err := os.Lstat(directory.path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
			!os.SameFile(directory.info, info) || !ownedDirectory(directory.path) {
			return nil, false
		}
	}
	for _, file := range p.files {
		if !file.matches(ctx, now) {
			return nil, false
		}
	}
	current := make([]Checkout, len(p.checkouts))
	for i, checkout := range p.checkouts {
		physical, err := physicalCheckout(registration.ID, checkout, common)
		if err != nil || checkout.GitDirectory != "" && !physical.Available {
			return nil, false
		}
		current[i] = physical
	}
	if !sameRoutingCheckouts(current, p.checkouts) || ctx.Err() != nil {
		return nil, false
	}
	return current, true
}

func (p gitTopologyProof) matches(ctx context.Context, now time.Time) bool {
	entries, err := os.ReadDir(p.registry)
	if p.absent {
		return errors.Is(err, os.ErrNotExist)
	}
	if err != nil || !ownedDirectory(p.registry) || len(entries) != len(p.names) {
		return false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			return false
		}
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, p.names) {
		return false
	}
	for _, link := range p.links {
		if !link.matches(ctx, now) {
			return false
		}
	}
	return ctx.Err() == nil
}

func captureGitLink(path string) (gitLinkProof, bool) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return gitLinkProof{path: path, absent: true}, true
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return gitLinkProof{}, false
	}
	target, err := os.Readlink(path)
	return gitLinkProof{path: path, target: target, modified: info.ModTime(), length: info.Size()}, err == nil
}

func (p gitLinkProof) matches(now time.Time) bool {
	info, err := os.Lstat(p.path)
	if p.absent {
		return errors.Is(err, os.ErrNotExist)
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 || info.Size() != p.length || !info.ModTime().Equal(p.modified) {
		return false
	}
	if !info.ModTime().After(now.Add(-gitModTimeCutoff)) {
		return true
	}
	target, err := os.Readlink(p.path)
	return err == nil && target == p.target
}

func (e *gitEvidence) configMatches(ctx context.Context) bool {
	now := time.Now()
	path, err := executablePath("git", map[string]string{"PATH": e.gitPath})
	if err != nil || path != "/usr/bin/git" {
		return false
	}
	if runtime.GOOS == "linux" {
		info, err := os.Lstat(path)
		if err != nil || e.systemGit == nil || !os.SameFile(info, e.systemGit) ||
			info.Mode() != e.systemGit.Mode() || info.Size() != e.systemGit.Size() || !info.ModTime().Equal(e.systemGit.ModTime()) {
			return false
		}
	} else if !e.xcodeSelection.matches(now) {
		return false
	}
	for _, path := range e.absent {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	for _, proof := range e.config {
		if !proof.matches(ctx, now) {
			return false
		}
	}
	return ctx.Err() == nil
}

func ownedDirectory(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	uid := os.Geteuid()
	return ok && uid >= 0 && uint64(stat.Uid) == uint64(uid)
}

func readGitMetadata(ctx context.Context, path string) (string, bool) {
	data, ok := readGitFile(ctx, path, gitMetadataLimit)
	return string(data), ok
}

func readGitFile(ctx context.Context, path string, limit int64) ([]byte, bool) {
	directory, err := safefs.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, false
	}
	data, _, err := safefs.ReadFile(ctx, directory, filepath.Base(path), limit)
	return data, errors.Join(err, directory.Close()) == nil
}

// validGitHead reports whether the content of a HEAD file names a branch or a
// commit. Git rejects a repository with another content.
func validGitHead(content string) bool {
	content = strings.TrimSuffix(content, "\n")
	if name, branch := strings.CutPrefix(content, "ref: refs/"); branch {
		return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
			return r <= ' ' || r == 0x7f || strings.ContainsRune(`~^:?*[\`, r)
		})
	}
	_, err := hex.DecodeString(content)
	return err == nil && (len(content) == 40 || len(content) == 64)
}

func gitPathAbsent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func (e *gitEvidence) project(ctx context.Context, p project.Project, scope checkoutScope) ([]Checkout, bool) {
	root, common := e.repositoryRoot, e.common
	primary, err := os.Lstat(common)
	if err != nil || !primary.IsDir() || !ownedDirectory(root) || !ownedDirectory(common) || ctx.Err() != nil {
		return nil, false
	}
	if head, ok := readGitMetadata(ctx, filepath.Join(common, "HEAD")); !ok || !validGitHead(head) ||
		!ownedDirectory(filepath.Join(common, "objects")) || !ownedDirectory(filepath.Join(common, "refs")) ||
		!gitPathAbsent(filepath.Join(common, "config.worktree")) || !gitPathAbsent(filepath.Join(common, "commondir")) {
		return nil, false
	}

	all := []Checkout{{Root: root, OriginalRoot: root, GitDirectory: common}}
	registry := filepath.Join(common, "worktrees")
	if gitPathAbsent(registry) {
		return e.finishProjection(ctx, p, scope, primary, nil, all)
	}
	if !ownedDirectory(registry) {
		return nil, false
	}
	// #nosec G304 -- registry is derived from the owner-verified common Git directory.
	directory, err := os.Open(registry)
	if err != nil {
		return nil, false
	}
	opened, statErr := directory.Stat()
	names, readErr := directory.ReadDir(gitWorktreeLimit + 1)
	closeErr := directory.Close()
	if statErr != nil || !opened.IsDir() || (readErr != nil && readErr != io.EOF) || closeErr != nil || len(names) > gitWorktreeLimit {
		return nil, false
	}
	for _, name := range names {
		if !name.IsDir() || ctx.Err() != nil {
			return nil, false
		}
		admin := filepath.Join(registry, name.Name())
		if !ownedDirectory(admin) {
			return nil, false
		}
		commondir, ok := readGitMetadata(ctx, filepath.Join(admin, "commondir"))
		if !ok || commondir != "../..\n" {
			return nil, false
		}
		marker, ok := readGitMetadata(ctx, filepath.Join(admin, "gitdir"))
		if !ok || !strings.HasSuffix(marker, "\n") {
			return nil, false
		}
		marker = strings.TrimSuffix(marker, "\n")
		if !filepath.IsAbs(marker) || filepath.Clean(marker) != marker || filepath.Base(marker) != ".git" {
			return nil, false
		}
		worktree := filepath.Dir(marker)
		// The scope compares paths. A record that reaches its worktree through
		// a link would hide that a target is inside this worktree. A record of
		// a deleted worktree contains no target.
		if physical, err := filepath.EvalSymlinks(worktree); err == nil && physical != worktree || err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		all = append(all, Checkout{Root: worktree, OriginalRoot: worktree, GitDirectory: admin})
	}
	return e.finishProjection(ctx, p, scope, primary, opened, all)
}

// linkedCheckout reports whether a worktree and its record in the common
// directory name each other. Other checkouts, such as one whose directory was
// deleted without "git worktree prune", do not concern a scope that has them
// only as boundaries or not at all.
func linkedCheckout(ctx context.Context, checkout Checkout) bool {
	worktree, admin := checkout.OriginalRoot, checkout.GitDirectory
	if head, ok := readGitMetadata(ctx, filepath.Join(admin, "HEAD")); !ok || !validGitHead(head) || !gitPathAbsent(filepath.Join(admin, "config.worktree")) {
		return false
	}
	link, ok := readGitMetadata(ctx, filepath.Join(worktree, ".git"))
	if !ok || link != "gitdir: "+admin+"\n" {
		return false
	}
	physical, err := filepath.EvalSymlinks(worktree)
	return err == nil && physical == worktree && ownedDirectory(worktree)
}

func (e *gitEvidence) finishProjection(ctx context.Context, p project.Project, scope checkoutScope, primary, registry os.FileInfo, all []Checkout) ([]Checkout, bool) {
	after, err := os.Lstat(e.common)
	if err != nil || !os.SameFile(primary, after) {
		return nil, false
	}
	if registry != nil {
		afterRegistry, err := os.Lstat(filepath.Join(e.common, "worktrees"))
		if err != nil || !os.SameFile(registry, afterRegistry) {
			return nil, false
		}
	} else if !gitPathAbsent(filepath.Join(e.common, "worktrees")) {
		return nil, false
	}
	scoped, err := scopeCheckouts(all, scope)
	if err != nil {
		return nil, false
	}
	var selected *Checkout
	if scope.includeNested {
		if found := deepestCheckout(scoped, scope.target); found != nil {
			selected = new(*found)
		}
	}
	for i, checkout := range scoped {
		boundary := scope.boundary(selected, checkout)
		if boundary {
			checkout.GitDirectory = ""
		} else if checkout.GitDirectory != e.common && !linkedCheckout(ctx, checkout) {
			return nil, false
		}
		physical, err := physicalCheckout(p.ID, checkout, e.common)
		if err != nil || !boundary && !physical.Available {
			return nil, false
		}
		scoped[i] = physical
	}
	return scoped, ctx.Err() == nil
}

func sameRoutingCheckouts(left, right []Checkout) bool {
	if len(left) != len(right) {
		return false
	}
	copyLeft, copyRight := slices.Clone(left), slices.Clone(right)
	slices.SortFunc(copyLeft, func(a, b Checkout) int { return strings.Compare(a.Root, b.Root) })
	slices.SortFunc(copyRight, func(a, b Checkout) int { return strings.Compare(a.Root, b.Root) })
	for i := range copyLeft {
		a, b := copyLeft[i], copyRight[i]
		if a.Root != b.Root || a.GitDirectory != b.GitDirectory || a.ID != b.ID || a.RepositoryID != b.RepositoryID ||
			a.Generation != b.Generation || a.Available != b.Available || a.Bare != b.Bare {
			return false
		}
	}
	return true
}
