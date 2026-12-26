package service

import (
	"cmp"
	"context"
	"errors"
	"maps"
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
	maxChoices = 1024 // that an answer can have
	// Each lookup starts a few short Git and Go processes.
	maxChoiceWorkers = 8
	// The user can change the registrations while Git runs.
	registrationAttempts = 3
)

type choiceTarget struct {
	project       project.Project
	root, profile string
}

// Choices lists the contexts of all registered projects. With a path it lists
// only those of the project that contains it, and also its profiles that fail,
// so the caller does not take another build for the one that it wants.
func (s *Service) Choices(ctx context.Context, path string) ([]bridge.Choice, error) {
	return s.choices(ctx, path, false)
}

// choices adds the worktree of a registered project if it is missing. For a load
// ahead, it adds no new project for another module of the repository, and lists
// only the default profile: the others can have their own Go command, and only
// a client chooses them.
func (s *Service) choices(ctx context.Context, path string, ahead bool) ([]bridge.Choice, error) {
	projects, err := s.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	var targets []choiceTarget
	if path != "" {
		targets, err = s.targetsAt(ctx, projects, path, ahead)
	} else {
		targets, err = s.allTargets(ctx, projects)
	}
	if err != nil {
		return nil, err
	}
	found, failed := make([]*bridge.Choice, len(targets)), make([]error, len(targets))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, target := range targets {
		group.Go(func() error {
			resolved, err := s.resolver.ResolveSession(groupCtx, target.project, target.root, target.profile, s.identity())
			if err != nil {
				failed[i] = err
				return ctx.Err() // One broken profile must not hide the others.
			}
			found[i] = &bridge.Choice{ContextID: resolved.ID, ProjectID: target.project.ID, Root: resolved.Root, Profile: target.profile, Default: target.profile == target.project.DefaultProfile}
			return s.remember(resolved)
		})
	}
	if err := group.Wait(); err != nil {
		if _, ok := errors.AsType[*contract.Error](err); ok {
			return nil, err
		}
		return nil, interrupted(err)
	}
	choices := []bridge.Choice{}
	for _, choice := range found {
		if choice != nil {
			choices = append(choices, *choice)
		}
	}
	if len(choices) > maxChoices {
		return nil, failure(contract.CodeResourceExhausted, nil)
	}
	if path != "" {
		none := len(choices) == 0
		for i, err := range failed {
			if err == nil {
				continue
			}
			if none {
				return nil, err // There is no other answer, so the reason matters.
			}
			target := targets[i]
			choices = append(choices, bridge.Choice{ProjectID: target.project.ID, Root: target.root, Profile: target.profile, Default: target.profile == target.project.DefaultProfile, Failure: err})
		}
	}
	slices.SortFunc(choices, func(a, b bridge.Choice) int {
		return cmp.Or(strings.Compare(a.Root, b.Root), strings.Compare(a.Profile, b.Profile), strings.Compare(a.ContextID, b.ContextID))
	})
	return choices, nil
}

// interrupted tells an expired deadline, after which the client can repeat the
// call, from a call that the client canceled.
func interrupted(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return failure(contract.CodeTimeout, err)
	}
	return failure(contract.CodeCancelled, err)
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
		return nil, interrupted(err)
	}
	var targets []choiceTarget
	for i, p := range projects {
		for _, checkout := range discovered[i] {
			root := projectRoot(p, discovered[i], checkout)
			if !checkout.Available || checkout.Bare || !isDirectory(root) {
				continue
			}
			for profile := range p.Profiles {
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

// targetsAt finds the project with a file or directory. It adds the worktree of
// a registered project if that is missing.
func (s *Service) targetsAt(ctx context.Context, projects []project.Project, path string, ahead bool) ([]choiceTarget, error) {
	if strings.HasPrefix(path, "file://") {
		var err error
		if path, err = watch.URIPath(path); err != nil {
			return nil, err
		}
	}
	if !filepath.IsAbs(path) {
		return nil, contract.NewContextPathError(false)
	}
	directory, err := directoryOf(path)
	if err != nil {
		return nil, err
	}
	for range registrationAttempts {
		targets, unknown := s.targetsOf(ctx, projects, directory, ahead)
		if codeOf(unknown) != contract.CodeUnknownContext {
			return targets, unknown
		}
		added, err := s.addWorktree(ctx, projects, directory, !ahead)
		switch {
		case codeOf(err) == contract.CodeStaleGeneration: // The registrations have changed meanwhile.
		case err != nil:
			return nil, err
		case !added:
			return nil, unknown
		}
		if projects, err = s.registry.List(ctx); err != nil {
			return nil, err
		}
	}
	return s.targetsOf(ctx, projects, directory, ahead)
}

// targetsOf finds the project with a directory, as a new session in that
// directory would.
func (s *Service) targetsOf(ctx context.Context, projects []project.Project, directory string, ahead bool) ([]choiceTarget, error) {
	owner, checkout, root, err := owner(ctx, projects, directory, s.resolver.DiscoverContaining)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return nil, contract.NewContextPathError(true)
	}
	module := moduleIn(checkout, directory)
	if module == "" && !workspace.Contains(root, directory) {
		return nil, contract.NewContextPathError(true)
	}
	// The project directory can be around a worktree, and its profile can name a
	// workspace file for the main checkout. Neither may answer for a worktree.
	worktree := ""
	if module == "" {
		if worktree, err = linkedWorktree(directory); err != nil {
			return nil, contract.NewDirError(err)
		}
	}
	var targets []choiceTarget
	for profile := range owner.Profiles {
		if ahead && profile != owner.DefaultProfile {
			continue
		}
		target := choiceTarget{*owner, root, profile}
		if worktree != "" {
			if target.root, err = s.rootInWorktree(ctx, target, worktree); err != nil {
				return nil, err
			}
			if target.root != "" {
				targets = append(targets, target)
			}
			continue
		}
		// The project directory serves its own module, its go.work file and the
		// modules in it.
		// Another module of the repository needs a context of its own.
		if module != root && module != "" {
			resolved, err := s.resolver.ResolveSession(ctx, *owner, root, profile, s.identity())
			if err != nil || resolved.WorkspaceFile != filepath.Join(module, "go.work") &&
				!slices.ContainsFunc(resolved.Modules, func(used workspace.Module) bool { return used.Directory == module }) {
				target.root = module
			}
		}
		targets = append(targets, target)
	}
	if len(targets) == 0 && worktree != "" {
		return nil, contract.NewContextPathError(true) // The caller lists its modules.
	}
	return targets, nil
}

// linkedWorktree returns the linked worktree around a directory, or "".
func linkedWorktree(directory string) (string, error) {
	checkout := workspace.CheckoutOf(directory)
	if checkout == "" {
		return "", nil
	}
	linked, err := watch.LinkedWorktree(checkout)
	if err != nil || !linked {
		return "", err
	}
	return checkout, nil
}

// rootInWorktree returns the directory that serves a project in a worktree:
// that of the target, if it has a module there, or else the counterpart of the
// module that it has in another checkout. The result is "" if there is none or
// several, and the client has to choose.
func (s *Service) rootInWorktree(ctx context.Context, target choiceTarget, worktree string) (string, error) {
	resolved, err := s.resolver.ResolveSession(ctx, target.project, target.root, target.profile, s.identity())
	if err != nil {
		if workspace.Contains(worktree, target.root) {
			return target.root, nil // The client gets this reason.
		}
		return "", ctx.Err()
	}
	repository, err := workspace.RepositoryOf(worktree)
	if err != nil {
		return "", contract.NewDirError(err)
	}
	var modules []string
	for _, module := range resolved.Modules {
		checkout := workspace.CheckoutOf(module.Directory)
		if checkout == worktree {
			return target.root, nil
		}
		if own, err := workspace.RepositoryOf(checkout); checkout == "" || err != nil || own != repository {
			continue
		}
		relative, err := filepath.Rel(checkout, module.Directory)
		if err != nil {
			continue
		}
		directory := filepath.Join(worktree, relative)
		// The directory can be a link or another repository there.
		if canonical, err := project.CanonicalPath(directory); err == nil && canonical == directory &&
			workspace.ModuleOf(directory) == directory && workspace.CheckoutOf(directory) == worktree {
			modules = append(modules, directory)
		}
	}
	if len(modules) != 1 {
		return "", nil
	}
	return modules[0], nil
}

// moduleIn returns the module or workspace around a directory, or "" if the
// checkout has none there.
func moduleIn(checkout *workspace.Checkout, directory string) string {
	if module := workspace.ModuleOf(directory); module != "" && workspace.Contains(checkout.Root, module) {
		return module
	}
	return ""
}

// containing finds the checkouts of a project around a directory.
type containing func(ctx context.Context, p project.Project, directory string) ([]workspace.Checkout, error)

// owner returns the project with the innermost checkout around a directory, and
// the project's directory in that checkout. If several projects share the
// checkout, the directory must be in one of them.
func owner(ctx context.Context, projects []project.Project, directory string, discover containing) (owner *project.Project, checkout *workspace.Checkout, root string, err error) {
	around := make([][]workspace.Checkout, len(projects))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, p := range projects {
		group.Go(func() error {
			checkouts, err := discover(groupCtx, p, directory)
			if err == nil {
				around[i] = checkouts
			}
			return ctx.Err()
		})
	}
	if err := group.Wait(); err != nil {
		return nil, nil, "", interrupted(err)
	}
	var sharing []int // the projects with this checkout
	for i := range projects {
		innermost := -1
		for j := range around[i] {
			if innermost < 0 || len(around[i][j].Root) > len(around[i][innermost].Root) {
				innermost = j
			}
		}
		if innermost < 0 {
			continue
		}
		candidate := &around[i][innermost]
		switch {
		case checkout == nil || len(candidate.Root) > len(checkout.Root):
			checkout, sharing = candidate, []int{i}
		case candidate.Root == checkout.Root:
			sharing = append(sharing, i)
		}
	}
	tie := false
	for _, i := range sharing {
		registered, err := discover(ctx, projects[i], projects[i].ResolvedRoot)
		if ctx.Err() != nil {
			return nil, nil, "", interrupted(ctx.Err())
		}
		if err != nil {
			if len(sharing) == 1 {
				return nil, nil, "", err
			}
			continue
		}
		candidate := projectRoot(projects[i], registered, *checkout)
		switch {
		case len(sharing) != 1 && !workspace.Contains(candidate, directory):
		case owner == nil || len(candidate) > len(root):
			owner, root, tie = &projects[i], candidate, false
		case candidate == root:
			tie = true
		}
	}
	if tie || owner == nil && len(sharing) > 1 {
		return nil, nil, "", failure(contract.CodeAmbiguousContext, nil)
	}
	return owner, checkout, root, nil
}

// Projects lists the registered projects with the contexts of their own
// directories. Worktrees are only counted, so this needs no Go process for
// each of them.
func (s *Service) Projects(ctx context.Context) ([]bridge.Project, error) {
	registered, err := s.registry.List(ctx)
	if err != nil {
		return nil, err
	}
	projects := make([]bridge.Project, len(registered))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, p := range registered {
		group.Go(func() error {
			projects[i].Root = p.ResolvedRoot
			checkouts, err := s.resolver.Discover(groupCtx, p)
			if err != nil {
				return ctx.Err() // One broken project must not hide the others.
			}
			for _, checkout := range checkouts {
				root := projectRoot(p, checkouts, checkout)
				if checkout.Available && !checkout.Bare && root != p.ResolvedRoot && isDirectory(root) {
					projects[i].Worktrees++
				}
			}
			for _, profile := range slices.Sorted(maps.Keys(p.Profiles)) {
				resolved, err := s.resolver.Resolve(groupCtx, p, p.ResolvedRoot, profile, s.identity())
				if err != nil {
					continue
				}
				if err := s.remember(resolved); err != nil {
					return err
				}
				projects[i].Contexts = append(projects[i].Contexts, bridge.Choice{ContextID: resolved.ID, ProjectID: p.ID, Root: resolved.Root, Profile: profile, Default: profile == p.DefaultProfile})
			}
			return ctx.Err()
		})
	}
	if err := group.Wait(); err != nil {
		if _, ok := errors.AsType[*contract.Error](err); ok {
			return nil, err
		}
		return nil, interrupted(err)
	}
	slices.SortFunc(projects, func(a, b bridge.Project) int { return strings.Compare(a.Root, b.Root) })
	return projects, nil
}
