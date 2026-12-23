//go:build !darwin && !linux

package workspace

import (
	"context"

	"github.com/go-extras/goplsd/internal/project"
)

// gitEvidence is deliberately unavailable on other systems until each platform has
// an equivalent ownership and configuration proof.
type gitEvidence struct{}

type gitEvidenceCacheEntry struct {
	ready chan struct{}
	proof *gitEvidence
}

func (r *Resolver) captureGitEvidence(context.Context, project.Project, string, []Checkout) *gitEvidence {
	return nil
}

func (r *Resolver) cachedGitCheckouts(context.Context, project.Project, string) ([]Checkout, bool) {
	return nil, false
}

func (r *Resolver) cachedGitContaining(context.Context, project.Project, string) ([]Checkout, bool) {
	return nil, false
}

func (*gitEvidence) checkouts(context.Context, project.Project, string) ([]Checkout, bool) {
	return nil, false
}

// ForgetRemovedRoots has nothing to forget without worktree bindings.
func (*Resolver) ForgetRemovedRoots() {}
