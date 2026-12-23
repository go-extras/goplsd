package service

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const (
	maxChoices = 1024
	// Each lookup starts a few short Git and Go processes.
	maxChoiceWorkers = 8
)

type choiceTarget struct {
	project       project.Project
	root, profile string
}

// Choices lists the contexts of all registered projects. With a path it lists
// only the contexts of the project that contains it.
func (s *Service) Choices(ctx context.Context, path string) ([]bridge.Choice, error) {
	projects, err := s.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	var targets []choiceTarget
	if path != "" {
		targets, err = s.targetsOf(ctx, projects, path)
	} else {
		targets, err = s.allTargets(ctx, projects)
	}
	if err != nil {
		return nil, err
	}
	found := make([]*bridge.Choice, len(targets))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, target := range targets {
		group.Go(func() error {
			resolved, err := s.resolver.Resolve(groupCtx, target.project, target.root, target.profile, s.identity())
			if err != nil {
				if ctx.Err() == nil && path != "" {
					return err // It is the only answer, so the reason matters.
				}
				return ctx.Err()
			}
			found[i] = &bridge.Choice{ContextID: resolved.ID, ProjectID: target.project.ID, Root: resolved.Root, Profile: target.profile}
			return s.remember(resolved)
		})
	}
	if err := group.Wait(); err != nil {
		if _, ok := errors.AsType[*contract.Error](err); ok {
			return nil, err
		}
		return nil, failure(contract.CodeCancelled, err)
	}
	choices := []bridge.Choice{}
	for _, choice := range found {
		if choice != nil {
			choices = append(choices, *choice)
		}
	}
	slices.SortFunc(choices, func(a, b bridge.Choice) int {
		return cmp.Or(strings.Compare(a.Root, b.Root), strings.Compare(a.Profile, b.Profile), strings.Compare(a.ContextID, b.ContextID))
	})
	return choices, nil
}

// allTargets finds the project directory in every checkout.
func (s *Service) allTargets(ctx context.Context, projects []project.Project) ([]choiceTarget, error) {
	discovered := make([][]workspace.Checkout, len(projects))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, p := range projects {
		group.Go(func() error {
			checkouts, err := s.resolver.Discover(groupCtx, p)
			if err == nil {
				discovered[i] = checkouts
			}
			return ctx.Err() // One broken project must not hide the others.
		})
	}
	if err := group.Wait(); err != nil {
		return nil, failure(contract.CodeCancelled, err)
	}
	var targets []choiceTarget
	for i, p := range projects {
		for _, checkout := range discovered[i] {
			root := projectRoot(p, discovered[i], checkout)
			if !checkout.Available || checkout.Bare || !isDirectory(root) {
				continue
			}
			for profile := range p.Profiles {
				if len(targets) == maxChoices {
					return nil, failure(contract.CodeResourceExhausted, nil)
				}
				targets = append(targets, choiceTarget{p, root, profile})
			}
		}
	}
	return targets, nil
}

// projectRoot returns the directory of a project in one of its checkouts. The
// module can be in a subdirectory of the repository.
func projectRoot(p project.Project, checkouts []workspace.Checkout, checkout workspace.Checkout) string {
	registered := ""
	for _, candidate := range checkouts {
		if len(candidate.Root) > len(registered) && workspace.Contains(candidate.Root, p.ResolvedRoot) {
			registered = candidate.Root
		}
	}
	relative, err := filepath.Rel(registered, p.ResolvedRoot)
	if registered == "" || err != nil {
		return checkout.Root
	}
	return filepath.Join(checkout.Root, relative)
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// targetsOf finds the project with a file or directory, as a new session in
// that directory would.
func (s *Service) targetsOf(ctx context.Context, projects []project.Project, path string) ([]choiceTarget, error) {
	if strings.HasPrefix(path, "file://") {
		var err error
		if path, err = watch.URIPath(path); err != nil {
			return nil, err
		}
	}
	if !filepath.IsAbs(path) {
		return nil, contract.NewContextPathError(false)
	}
	directory, err := project.CanonicalPath(path)
	if err != nil {
		return nil, failure(contract.CodeUnavailableRoot, err)
	}
	for !isDirectory(directory) && directory != filepath.Dir(directory) {
		directory = filepath.Dir(directory)
	}
	module := directory
	for !isFile(filepath.Join(module, "go.mod")) && module != filepath.Dir(module) {
		module = filepath.Dir(module)
	}
	owner, checkout, err := s.owner(ctx, projects, directory)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return nil, contract.NewContextPathError(true)
	}
	registered, err := s.resolver.DiscoverContaining(ctx, *owner, owner.ResolvedRoot)
	if err != nil {
		return nil, err
	}
	root := projectRoot(*owner, registered, *checkout)
	inModule := workspace.Contains(checkout.Root, module)
	if !workspace.Contains(root, directory) && !inModule {
		return nil, contract.NewContextPathError(true)
	}
	var targets []choiceTarget
	for profile := range owner.Profiles {
		target := choiceTarget{*owner, root, profile}
		// The project directory serves its own module and those of its go.work.
		// Another module of the repository needs a context of its own.
		if module != root && inModule {
			resolved, err := s.resolver.Resolve(ctx, *owner, root, profile, s.identity())
			if err != nil || !slices.ContainsFunc(resolved.Modules, func(used workspace.Module) bool { return used.Directory == module }) {
				target.root = module
			}
		}
		targets = append(targets, target)
	}
	return targets, nil
}

// owner returns the project with the innermost checkout around a directory.
func (s *Service) owner(ctx context.Context, projects []project.Project, directory string) (*project.Project, *workspace.Checkout, error) {
	containing := make([][]workspace.Checkout, len(projects))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, p := range projects {
		group.Go(func() error {
			checkouts, err := s.resolver.DiscoverContaining(groupCtx, p, directory)
			if err == nil {
				containing[i] = checkouts
			}
			return ctx.Err()
		})
	}
	if err := group.Wait(); err != nil {
		return nil, nil, failure(contract.CodeCancelled, err)
	}
	var owner *project.Project
	var innermost *workspace.Checkout
	for i := range projects {
		for j := range containing[i] {
			if candidate := &containing[i][j]; innermost == nil || len(candidate.Root) > len(innermost.Root) {
				owner, innermost = &projects[i], candidate
			}
		}
	}
	return owner, innermost, nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
