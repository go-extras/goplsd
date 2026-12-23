package service

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/go-extras/goplsd/internal/access"
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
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
	if root, name, id := s.accessRoot(selection); filepath.IsAbs(root) {
		// The rest of the check uses the root, so it comes first.
		if blocked = s.access.Check(ctx, accessLimit, root); blocked == nil && ctx.Err() == nil {
			profile = s.registeredProfile(ctx, root, name, id)
		}
	}
	if blocked == nil {
		blocked = s.access.Check(ctx, accessLimit, s.resolver.CacheDirectories(profile)...)
	}
	if blocked == nil {
		if err := ctx.Err(); err != nil {
			return interrupted(err)
		}
		return nil
	}
	problems := map[access.Reason]contract.AccessProblem{
		access.Waiting: contract.AccessWaiting, access.Refused: contract.AccessRefused, access.Forbidden: contract.AccessForbidden,
	}
	return contract.NewAccessError(problems[blocked.Reason], blocked.Path, runtime.GOOS == "darwin")
}

// accessRoot returns the directory and the profile of a selection. A
// selection of several directories has none. Only a context knows its project.
func (s *Service) accessRoot(selection bridge.Selection) (root, profile, projectID string) {
	if selection.ContextID != "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		record := s.contexts[selection.ContextID]
		return record.Context.Root, record.Context.Profile.Name, record.Context.ProjectID
	}
	switch {
	case selection.Root != "":
		root = selection.Root
	case len(selection.Roots) == 1:
		if path, err := watch.URIPath(selection.Roots[0]); err == nil {
			root = path
		}
	case len(selection.Roots) == 0:
		root = selection.CWD
	}
	return root, selection.Profile, ""
}

// registeredProfile finds the settings by path only. A profile seldom has
// caches of its own, and a full resolution can wait for the same directory.
// For the same reason it does not look at the roots of other projects.
func (s *Service) registeredProfile(ctx context.Context, root, name, projectID string) project.Profile {
	root, err := project.CanonicalPath(root)
	if err != nil {
		return project.Profile{}
	}
	projects, err := s.registry.Registrations(ctx)
	if err != nil {
		return project.Profile{}
	}
	if projectID != "" {
		projects = slices.DeleteFunc(projects, func(p project.Project) bool { return p.ID != projectID })
		if len(projects) == 1 {
			return projects[0].Profiles[name]
		}
	}
	owner := ownerOf(projects, root)
	// A linked worktree belongs to the project of its repository, wherever it
	// lies, unless it is a project of its own.
	if original, worktree, ok := watch.MainCheckoutPath(root); ok && !workspace.Contains(worktree, owner.ResolvedRoot) {
		projects = slices.DeleteFunc(projects, func(p project.Project) bool { return p.Discovery != "git" })
		if p := ownerOf(projects, original); p.ID != "" {
			owner = p
		}
	}
	if name == "" {
		name = owner.DefaultProfile
	}
	return owner.Profiles[name]
}

// ownerOf returns the innermost project around a directory. An entry of the
// first registry format does not tell where links in its root lead. It is only
// resolved if no project matches by name.
func ownerOf(projects []project.Project, directory string) project.Project {
	projects = slices.Clone(projects)
	links := false
	for i := range projects {
		if projects[i].ResolvedRoot == "" {
			projects[i].ResolvedRoot, links = filepath.Clean(projects[i].Root), true
		}
	}
	owner := innermost(projects, directory)
	if owner.ID != "" || !links {
		return owner
	}
	for i := range projects {
		if resolved, err := project.CanonicalPath(projects[i].ResolvedRoot); err == nil {
			projects[i].ResolvedRoot = resolved
		}
	}
	return innermost(projects, directory)
}

func innermost(projects []project.Project, directory string) (owner project.Project) {
	for _, p := range projects {
		if workspace.Contains(p.ResolvedRoot, directory) && len(p.ResolvedRoot) > len(owner.ResolvedRoot) {
			owner = p
		}
	}
	return owner
}
