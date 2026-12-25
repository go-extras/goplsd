package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/mod/modfile"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

// Enroll registers the module around a path that no project has. Agents clone
// repositories and write small modules all day, and nobody registers them. The
// registration has the default settings and goes with its directory. The result
// tells whether the path can have a project now.
//
// The path can come from a tool call, so only a client whose user let goplsd
// register projects can call this. A dependency is not a project.
func (s *Service) Enroll(ctx context.Context, path string) (added bool, err error) {
	directory, err := directoryOf(path)
	if err != nil {
		return false, err
	}
	module := workspace.ModuleOf(directory)
	if module == "" || isShared(module) || s.isDependency(module) {
		return false, nil
	}
	root := module
	checkout := workspace.CheckoutOf(module)
	if checkout != "" && !isShared(checkout) {
		root = checkout // The other modules of the checkout belong to it.
	}
	projects, err := s.registry.List(ctx)
	if err != nil {
		return false, err
	}
	for _, p := range projects {
		// Another call can have registered it just now. If not, the project has
		// a problem, and the caller gets its reason.
		if workspace.CheckoutOf(p.ResolvedRoot) == checkout && workspace.Contains(p.ResolvedRoot, directory) {
			return true, nil
		}
		if checkout != "" && p.Discovery != "none" && mayHaveWorktree(p, checkout) {
			return false, nil
		}
	}
	note, err := noteOf(root)
	if err != nil {
		return false, failure(contract.CodeUnavailableRoot, err)
	}
	_, err = s.registry.AddWorktree(ctx, project.Config{Root: root, Discovery: "none"}, note)
	if codeOf(err) == contract.CodeConflict {
		return true, nil // Another client was faster.
	}
	return err == nil, err
}

// directoryOf returns the innermost existing directory of an absolute path.
func directoryOf(path string) (string, error) {
	directory, err := project.CanonicalPath(path)
	if err != nil {
		return "", failure(contract.CodeUnavailableRoot, err)
	}
	for !isDirectory(directory) && directory != filepath.Dir(directory) {
		directory = filepath.Dir(directory)
	}
	return directory, nil
}

// isShared reports whether a directory contains more than one project can own:
// the home directory or one for temporary files. A forgotten go.mod there would
// make goplsd watch everything below it.
func isShared(directory string) bool {
	shared := []string{os.TempDir()}
	if home, err := os.UserHomeDir(); err == nil {
		shared = append(shared, home)
	}
	if filepath.Separator == '/' {
		shared = append(shared, "/tmp", "/var/tmp")
	}
	return slices.ContainsFunc(shared, func(other string) bool {
		resolved, err := project.CanonicalPath(other)
		return err == nil && workspace.Contains(directory, resolved)
	})
}

// isDependency reports whether a module is in the module cache or in a Go SDK.
func (s *Service) isDependency(module string) bool {
	for _, cache := range s.resolver.CacheDirectories(project.Profile{}) {
		if resolved, err := project.CanonicalPath(cache); err == nil && workspace.Contains(resolved, module) {
			return true
		}
	}
	declares := func(directory, path string) bool {
		name := filepath.Join(directory, "go.mod")
		// Reading something else than a file, such as a pipe, could block.
		if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
			return false
		}
		data, err := os.ReadFile(name) // #nosec G304 -- Only the module path is used.
		return err == nil && modfile.ModulePath(data) == path
	}
	// The SDK has more modules below std and cmd, for example as test data, and
	// one in the directory misc beside src.
	for directory := module; ; directory = filepath.Dir(directory) {
		source := filepath.Join(directory, "src")
		if declares(directory, "std") || declares(directory, "cmd") ||
			declares(source, "std") && declares(filepath.Join(source, "cmd"), "cmd") {
			return true
		}
		if directory == filepath.Dir(directory) {
			return false
		}
	}
}

// mayHaveWorktree reports whether a checkout is a worktree of a project that
// covers its worktrees. The project should have answered for it, so Git fails
// there. Another registration would answer with other settings.
func mayHaveWorktree(p project.Project, checkout string) bool {
	linked, err := watch.LinkedWorktree(checkout)
	if err != nil || !linked {
		return err != nil
	}
	registered := workspace.CheckoutOf(p.ResolvedRoot)
	if registered == "" {
		return false
	}
	own, errOwn := repositoryOf(checkout)
	other, errOther := repositoryOf(registered)
	return errOwn != nil || errOther != nil || own == other
}

// repositoryOf returns the Git directory that all worktrees of a checkout share.
func repositoryOf(checkout string) (string, error) {
	git, err := watch.WorktreeGitDirectory(checkout)
	if err != nil {
		return "", err
	}
	if git == "" {
		git = filepath.Join(checkout, ".git")
	} else {
		git = filepath.Dir(filepath.Dir(git)) // without worktrees/NAME
	}
	return project.CanonicalPath(git)
}

// noteOf tells how to find out that the directory of a registration is gone.
func noteOf(root string) (project.Worktree, error) {
	note := project.Worktree{Root: root}
	git, err := watch.WorktreeGitDirectory(root)
	if err != nil {
		return note, err
	}
	if git != "" {
		note.GitDirectory = git
		return note, nil
	}
	note.Volume, err = workspace.VolumeOf(root)
	return note, err
}

// directoryGone reports whether a directory that is no Git worktree was
// deleted. A missing one can also be on a volume that is not mounted.
func directoryGone(note project.Worktree) bool {
	if _, err := os.Lstat(note.Root); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	above := filepath.Dir(note.Root)
	for !isDirectory(above) && above != filepath.Dir(above) {
		above = filepath.Dir(above)
	}
	volume, err := workspace.VolumeOf(above)
	return err == nil && volume == note.Volume
}
