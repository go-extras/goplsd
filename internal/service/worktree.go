package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"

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
