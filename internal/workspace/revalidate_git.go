package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/project"
)

type gitAnchorIdentity struct {
	device       int32
	inode        uint64
	birthSeconds int64
	birthNanos   int64
}

type gitAnchorObservation struct {
	identity gitAnchorIdentity
	modified [2]int64
	changed  [2]int64
}

// A normal main checkout can prove its common directory at the bound path.
// Publication still requires a current Git listing and selected membership.
type gitAnchorEvidence struct {
	path     string
	identity gitAnchorIdentity
}

func captureGitAnchor(p project.Project, selected Checkout) gitAnchorEvidence {
	root := p.ResolvedRoot
	if p.Discovery != "git" || !filepath.IsAbs(root) || strings.ContainsRune(root, '\n') {
		return gitAnchorEvidence{}
	}
	anchor := filepath.Join(root, ".git")
	if selected.RepositoryID != "r-"+hashStrings(p.ID, anchor)[:32] {
		return gitAnchorEvidence{}
	}
	observed, ok := readGitAnchor(anchor)
	if !ok || !supportsGitAnchor(anchor) {
		return gitAnchorEvidence{}
	}
	return gitAnchorEvidence{path: anchor, identity: observed.identity}
}

func readGitAnchor(path string) (gitAnchorObservation, bool) {
	canonical, err := project.CanonicalPath(path)
	if err != nil || canonical != path {
		return gitAnchorObservation{}, false
	}
	first, ok := platformGitAnchor(path)
	if !ok {
		return gitAnchorObservation{}, false
	}
	// A commondir file overrides Git's ordinary main-directory layout.
	if _, err := os.Lstat(filepath.Join(path, "commondir")); !os.IsNotExist(err) {
		return gitAnchorObservation{}, false
	}
	last, ok := platformGitAnchor(path)
	return last, ok && first == last
}

func (e gitAnchorEvidence) checkoutCurrent(ctx context.Context, resolver *Resolver, p project.Project, previous Checkout, root string) bool {
	if e.path == "" || root != previous.Root || strings.ContainsRune(root, '\n') || ctx.Err() != nil {
		return false
	}
	first, ok := readGitAnchor(e.path)
	if !ok || first.identity != e.identity {
		return false
	}
	markers, ok := readLinkedGitMarkers(p.ResolvedRoot, previous, e.identity.device)
	if !ok {
		return false
	}
	environment := resolver.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil {
		return false
	}
	gitEnv := environmentList(environment)
	var data []byte
	var listErr error
	var listing sync.WaitGroup
	listing.Go(func() {
		data, listErr = resolver.command(ctx, git, p.ResolvedRoot, gitEnv, []string{"worktree", "list", "--porcelain", "-z"})
	})
	gitDirectory, memberErr := resolver.checkoutMembership(ctx, git, root, e.path, gitEnv)
	listing.Wait()
	if listErr != nil || memberErr != nil || gitDirectory != previous.GitDirectory || ctx.Err() != nil {
		return false
	}
	checkouts, err := ParseWorktrees(data)
	if err != nil || checkouts[0].Bare || checkouts[0].Root != p.ResolvedRoot {
		return false
	}
	checkouts, err = scopeCheckouts(checkouts, checkoutScope{target: root, includeNested: true})
	if err != nil || len(checkouts) != 1 || checkouts[0].Root != root || checkouts[0].Bare {
		return false
	}
	listed := checkouts[0]
	listed.Root, listed.GitDirectory = listed.OriginalRoot, gitDirectory
	current, err := physicalCheckout(p.ID, listed, e.path)
	if err != nil || !current.Available || current.Root != root || current.ID != previous.ID || current.Generation != previous.Generation {
		return false
	}
	last, ok := readGitAnchor(e.path)
	if !ok || first != last {
		return false
	}
	currentMarkers, ok := readLinkedGitMarkers(p.ResolvedRoot, previous, e.identity.device)
	return ok && currentMarkers == markers && ctx.Err() == nil
}

// The two Git reads can start in either order. Fence the per-worktree
// pointers across both reads so output from a moved binding cannot be
// combined with a listing made after its metadata changed.
func readLinkedGitMarkers(main string, selected Checkout, device int32) ([3]gitAnchorObservation, bool) {
	var markers [3]gitAnchorObservation
	if selected.Root == main {
		return markers, true // The registered common-directory fence covers .git.
	}
	paths := [...]string{filepath.Join(selected.Root, ".git"), filepath.Join(selected.GitDirectory, "gitdir"), filepath.Join(selected.GitDirectory, "commondir")}
	for index, path := range paths {
		observed, ok := platformGitMarker(path)
		if !ok || observed.identity.device != device {
			return markers, false
		}
		markers[index] = observed
	}
	return markers, true
}
