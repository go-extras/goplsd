package service

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/workspace"
)

// addWorktree registers the project in the checkout around a directory if Git
// lists this checkout for a repository that has a registration. Automatic
// registrations cover only one checkout, but agents create worktrees beside it
// all the time. The path can come from a tool call, so the directory itself
// cannot claim that it belongs to the repository.
func (s *Service) addWorktree(ctx context.Context, projects []project.Project, directory string) (added bool, err error) {
	if workspace.CheckoutOf(directory) == "" {
		return false, nil // The projects need no Git process.
	}
	projects = slices.DeleteFunc(slices.Clone(projects), func(p project.Project) bool { return p.Discovery != "none" })
	for i := range projects {
		projects[i].Discovery = "git" // Only to ask for the checkouts.
	}
	related, checkout, root, err := owner(ctx, projects, directory, s.resolver.DiscoverContaining)
	module := workspace.ModuleOf(directory)
	config := project.Config{Discovery: "none"}
	switch {
	case ctx.Err() != nil:
		return false, interrupted(ctx.Err())
	case err != nil && codeOf(err) == contract.CodeAmbiguousContext:
		// Several projects have this checkout, and the directory is in none.
		config.Root = module
	case err != nil || related == nil:
		return false, nil // The path stays unknown.
	case workspace.Contains(root, directory):
		config = inWorktree(related.Config, related.ResolvedRoot, root)
	default:
		config.Root = moduleIn(checkout, directory)
	}
	if config.Root == "" {
		return false, nil
	}
	_, err = s.registry.Add(ctx, config)
	if err != nil && codeOf(err) != contract.CodeConflict { // Another client was faster.
		return false, err
	}
	return true, nil
}

// inWorktree returns the settings of a project for its directory in another
// checkout.
func inWorktree(config project.Config, registered, root string) project.Config {
	from, to := workspace.CheckoutOf(registered), workspace.CheckoutOf(root)
	profiles := make(map[string]project.Profile, len(config.Profiles))
	for name, profile := range config.Profiles {
		if workspace.Contains(from, profile.GOWORK) {
			if inside, err := filepath.Rel(from, profile.GOWORK); err == nil {
				profile.GOWORK = filepath.Join(to, inside)
			}
		}
		profiles[name] = profile
	}
	return project.Config{Root: root, Discovery: "none", DefaultProfile: config.DefaultProfile, Profiles: profiles, DirectoryFilters: config.DirectoryFilters}
}

func codeOf(err error) contract.Code {
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		return failure.Data().Code
	}
	return ""
}
