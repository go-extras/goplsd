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
func (s *Service) addWorktree(ctx context.Context, projects []project.Project, directory string) (added bool, err error) {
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
		// The user can have changed the settings while Git ran.
		current, err := s.registry.Get(ctx, original.project.ID)
		if err != nil || current.Revision != original.project.Revision {
			return false, failure(contract.CodeStaleGeneration, err)
		}
	default:
		// No registration is for this directory, so its module is a new project.
		if config.Root = workspace.ModuleOf(directory); config.Root == "" || !workspace.Contains(checkout, config.Root) {
			return false, nil
		}
	}
	p, err := s.registry.Add(ctx, config)
	if codeOf(err) == contract.CodeConflict {
		return true, nil // Another client was faster.
	}
	if err != nil {
		return false, err
	}
	s.noteWorktree(ctx, p)
	return true, nil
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
		if p.Discovery != "none" || !p.Available {
			continue // A Git registration already covers its worktrees.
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

// noteWorktree remembers a registration that goplsd made on its own for a
// linked worktree, so it can be removed together with the worktree.
func (s *Service) noteWorktree(ctx context.Context, p project.Project) {
	checkout := workspace.CheckoutOf(p.ResolvedRoot)
	if checkout == "" {
		return
	}
	directory, err := watch.WorktreeGitDirectory(checkout)
	if err == nil && directory != "" {
		err = s.registry.NoteWorktree(ctx, p.ID, project.Worktree{Root: checkout, GitDirectory: directory})
	}
	if err != nil { // The registration works without the note.
		s.config.Logger.Warn("worktree not noted", "projectId", p.ID, "error", err)
	}
}

// ownRegistration reports whether a client registered a directory without any
// choice of its user, as the launcher does. Nothing is lost if goplsd removes
// such a registration: the next session makes it again.
func ownRegistration(config project.Config) bool {
	return reflect.DeepEqual(config, project.Config{Root: config.Root, Discovery: "none"})
}

// forgetWorktrees removes the noted registrations whose worktree is gone. The
// user can have changed the settings of a registration, and then it stays.
func (s *Service) forgetWorktrees(ctx context.Context) error {
	notes, err := s.registry.Worktrees(ctx)
	if err != nil || len(notes) == 0 {
		return err
	}
	projects, err := s.registry.Registrations(ctx)
	if err != nil {
		return err
	}
	for _, p := range projects {
		note, ok := notes[p.ID]
		if !ok || p.Revision != 1 || !worktreeGone(note) {
			continue
		}
		p, removeErr := s.registry.Remove(ctx, p.ID, p.Revision)
		if _, committed := errors.AsType[*project.CommittedError](removeErr); removeErr != nil && !committed {
			err = errors.Join(err, removeErr)
			continue
		}
		_, removeErr = s.finishMutation(ctx, p, removeErr, "worktree_removed")
		err = errors.Join(err, removeErr)
	}
	return err
}

// worktreeGone follows the rule of git worktree prune. A missing directory can
// also be on a volume that is not mounted: for that, the repository must be
// there, and Git has a lock.
func worktreeGone(worktree project.Worktree) bool {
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
