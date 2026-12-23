package service

import (
	"context"
	"path/filepath"
	"runtime"
	"time"

	"github.com/go-extras/goplsd/internal/access"
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/workspace"
)

// accessLimit is long for a healthy disk on a busy machine, and short for an
// agent that waits for the reason.
const accessLimit = 2 * time.Second

// Access returns an error that names a directory which goplsd cannot read: the
// selected root or one of its Go caches. Without a root it checks the caches
// of the service.
func (s *Service) Access(ctx context.Context, selection bridge.Selection) error {
	var profile project.Profile
	var blocked *access.Blocked
	if root := selection.Root; filepath.IsAbs(root) {
		// The rest of the check uses the root, so it comes first.
		if blocked = s.access.Check(ctx, accessLimit, root); blocked == nil {
			profile = s.registeredProfile(ctx, root, selection.Profile)
		}
	}
	if blocked == nil {
		blocked = s.access.Check(ctx, accessLimit, s.resolver.CacheDirectories(profile)...)
	}
	if blocked == nil {
		return nil
	}
	problems := map[access.Reason]contract.AccessProblem{
		access.Waiting: contract.AccessWaiting, access.Refused: contract.AccessRefused, access.Forbidden: contract.AccessForbidden,
	}
	return contract.NewAccessError(problems[blocked.Reason], blocked.Path, runtime.GOOS == "darwin")
}

// registeredProfile finds the settings by path only. A profile seldom has
// caches of its own, and a full resolution can wait for the same directory.
func (s *Service) registeredProfile(ctx context.Context, root, name string) project.Profile {
	root, err := project.CanonicalPath(root)
	if err != nil {
		return project.Profile{}
	}
	projects, err := s.registry.List(ctx)
	if err != nil {
		return project.Profile{}
	}
	var owner project.Project
	for _, p := range projects {
		if workspace.Contains(p.ResolvedRoot, root) && len(p.ResolvedRoot) > len(owner.ResolvedRoot) {
			owner = p
		}
	}
	if name == "" {
		name = owner.DefaultProfile
	}
	return owner.Profiles[name]
}
