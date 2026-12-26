package service

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

// addWorktree registers the project in the checkout around a directory if Git
// lists this checkout for a repository that has a registration. Automatic
// registrations cover only one checkout, but agents create worktrees beside it
// all the time. The path can come from a tool call, so the directory itself
// cannot claim that it belongs to the repository.
//
// The checkout can also have a module without a registration in the other ones.
// It becomes a new project only with newProjects.
func (s *Service) addWorktree(ctx context.Context, projects []project.Project, directory string, newProjects bool) (added bool, err error) {
	checkout := workspace.CheckoutOf(directory)
	if checkout == "" {
		return false, nil // The projects need no Git process.
	}
	relatives, err := s.relatives(ctx, projects, checkout)
	if err != nil || len(relatives) == 0 {
		return false, err
	}
	config := project.Config{Discovery: "none"}
	original, err := closestRelative(relatives, directory)
	switch {
	case err != nil:
		return false, err
	case original != nil:
		config = inWorktree(original.project.Config, original.project.ResolvedRoot, original.root)
	case !newProjects:
		return false, nil
	default:
		// No registration is for this directory, so its module is a new project.
		if config.Root = workspace.ModuleOf(directory); config.Root == "" || !workspace.Contains(checkout, config.Root) {
			return false, nil
		}
	}
	_, err = s.register(ctx, config, projects)
	if codeOf(err) == contract.CodeConflict {
		return true, nil // Another client was faster.
	}
	return err == nil, err
}

// relative is a project in another checkout of the same repository.
type relative struct {
	project project.Project
	root    string // the directory of the project in the new checkout
}

func (s *Service) relatives(ctx context.Context, projects []project.Project, checkout string) ([]relative, error) {
	found := make([]*relative, len(projects))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxChoiceWorkers)
	for i, p := range projects {
		if p.Discovery != "none" || !p.Available || workspace.Contains(p.ResolvedRoot, checkout) {
			continue // A Git registration already covers its worktrees, and any one those below it.
		}
		group.Go(func() error {
			git := p
			git.Discovery = "git" // Only to ask for the checkouts.
			around, err := s.resolver.DiscoverContaining(groupCtx, git, checkout)
			if err != nil {
				return ctx.Err() // One broken project must not hide the others.
			}
			// A repository below a worktree is not a part of it.
			at := slices.IndexFunc(around, func(c workspace.Checkout) bool { return c.Root == checkout })
			if at < 0 {
				return nil
			}
			registered, err := s.resolver.DiscoverContaining(groupCtx, git, p.ResolvedRoot)
			if err != nil {
				return ctx.Err()
			}
			found[i] = &relative{p, projectRoot(git, registered, around[at])}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, interrupted(err)
	}
	var relatives []relative
	for _, r := range found {
		if r != nil {
			relatives = append(relatives, *r)
		}
	}
	return relatives, nil
}

// closestRelative returns the project whose settings fit a directory, or nil if
// none is for it. The same project can have a registration in several checkouts.
// That of the main checkout counts, because the user sets it up. Without one,
// the settings must agree.
func closestRelative(relatives []relative, directory string) (*relative, error) {
	var closest []relative
	for _, r := range relatives {
		switch {
		case !workspace.Contains(r.root, directory):
		case len(closest) == 0 || len(r.root) > len(closest[0].root):
			closest = []relative{r}
		case r.root == closest[0].root:
			closest = append(closest, r)
		}
	}
	if len(closest) == 0 {
		return nil, nil
	}
	for i := range closest {
		if linked, err := watch.LinkedWorktree(workspace.CheckoutOf(closest[i].project.ResolvedRoot)); err == nil && !linked {
			return &closest[i], nil
		}
	}
	settings := func(r relative) project.Config { return inWorktree(r.project.Config, r.project.ResolvedRoot, r.root) }
	for _, other := range closest[1:] {
		if !reflect.DeepEqual(settings(other), settings(closest[0])) {
			return nil, failure(contract.CodeAmbiguousContext, nil)
		}
	}
	return &closest[0], nil
}

// register adds a registration that no user asked for. In a linked worktree it
// goes with the worktree. Nothing is lost then: the next session there makes a
// new one. If the settings follow from the known registrations, these must still
// be the same, because the user can have changed one while Git ran.
func (s *Service) register(ctx context.Context, config project.Config, known []project.Project) (project.Project, error) {
	add := func(worktree *project.Worktree) (project.Project, error) {
		switch {
		case known != nil:
			return s.registry.AddAfter(ctx, known, config, worktree)
		case worktree != nil:
			return s.registry.AddWorktree(ctx, config, *worktree)
		}
		return s.registry.Add(ctx, config)
	}
	root, err := project.CanonicalPath(config.Root)
	if err != nil {
		return add(nil) // It has the right error for this.
	}
	if checkout := workspace.CheckoutOf(root); checkout != "" {
		directory, err := watch.WorktreeGitDirectory(checkout)
		if err == nil && directory != "" {
			return add(&project.Worktree{Root: checkout, GitDirectory: directory})
		}
		if err != nil {
			s.config.Logger.Warn("the registration stays after its worktree", "error", err)
		}
	}
	return add(nil)
}

// forgetWorktrees removes the registrations of register and Enroll whose
// directory is gone.
func (s *Service) forgetWorktrees(ctx context.Context) error {
	notes, err := s.registry.Worktrees(ctx)
	if err != nil {
		return err
	}
	for id, worktree := range notes {
		if !worktreeGone(worktree) {
			continue
		}
		// The registry asks again under its lock, because a client can create the
		// worktree anew at any time.
		p, removed, removeErr := s.registry.RemoveWorktree(ctx, id, worktreeGone)
		if _, committed := errors.AsType[*project.CommittedError](removeErr); removed && (removeErr == nil || committed) {
			_, removeErr = s.finishMutation(ctx, p, removeErr, "worktree_removed")
		}
		err = errors.Join(err, removeErr)
	}
	return err
}

// worktreeGone follows the rule of git worktree prune. A missing directory can
// also be on a volume that is not mounted: for that, the repository must be
// there, and Git has a lock.
func worktreeGone(worktree project.Worktree) bool {
	if worktree.GitDirectory == "" {
		return directoryGone(worktree)
	}
	missing := func(path string) bool {
		_, err := os.Lstat(path)
		return errors.Is(err, fs.ErrNotExist)
	}
	return missing(worktree.Root) && isDirectory(filepath.Dir(filepath.Dir(worktree.GitDirectory))) &&
		missing(filepath.Join(worktree.GitDirectory, "locked"))
}

// inWorktree returns the settings of a project for its directory in another
// checkout.
func inWorktree(config project.Config, registered, root string) project.Config {
	from, to := workspace.CheckoutOf(registered), workspace.CheckoutOf(root)
	moved := func(path string) string {
		if inside, err := filepath.Rel(from, path); err == nil && workspace.Contains(from, path) {
			return filepath.Join(to, inside)
		}
		return path
	}
	profiles := make(map[string]project.Profile, len(config.Profiles))
	for name, profile := range config.Profiles {
		profile.GOWORK = moved(profile.GOWORK)
		if file, ok := profile.Env["GOWORK"]; ok {
			profile.Env = maps.Clone(profile.Env)
			profile.Env["GOWORK"] = moved(file)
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
