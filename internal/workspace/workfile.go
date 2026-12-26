package workspace

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/mod/modfile"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
)

const workFileLimit = 2 << 20

// UsedModules returns the directories that a go.work file names and that exist.
func UsedModules(ctx context.Context, file string) ([]string, error) {
	canonical, err := project.CanonicalPath(file)
	if err != nil {
		return nil, err
	}
	dir, err := safefs.OpenRoot(filepath.Dir(canonical))
	if err != nil {
		return nil, err
	}
	data, _, err := safefs.ReadFile(ctx, dir, filepath.Base(canonical), workFileLimit)
	if err = errors.Join(err, dir.Close()); err != nil {
		return nil, err
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return nil, err
	}
	var modules []string
	for _, use := range work.Use {
		path := filepath.FromSlash(use.Path)
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(file), path)
		}
		if path, err = project.CanonicalPath(path); err == nil {
			modules = append(modules, path)
		}
	}
	return modules, nil
}

// workspaceFor returns the settings of a profile for a directory. A workspace
// file without a module of this directory cannot answer for it. The go command
// refuses to work there, and the engine would answer from the modules that the
// file does name. That happens in a Git worktree if the profile names a file
// outside the repository: its use directives are for the main checkout.
//
// The directory then gets the workspace that the go command finds by itself, or
// its module stands alone. The second result is the file that has no effect.
func (r *Resolver) workspaceFor(ctx context.Context, configured project.Profile, root string) (project.Profile, string) {
	module := ModuleOf(root)
	if info, err := os.Lstat(filepath.Join(module, "go.mod")); module == "" || err != nil || !info.Mode().IsRegular() {
		return configured, ""
	}
	serves := func(file string) bool {
		modules, err := UsedModules(ctx, file)
		// The resolver has a better reason for a file that it cannot read.
		return err != nil || slices.ContainsFunc(modules, func(used string) bool { return used == module || Contains(root, used) })
	}
	named := cmp.Or(configured.GOWORK, configured.Env["GOWORK"], environmentMap(r.environment)["GOWORK"])
	found := enclosingWorkspace(root)
	file := cmp.Or(named, found)
	if file == "" || file == "off" || !filepath.IsAbs(file) || serves(file) {
		return configured, ""
	}
	if found == "" || !serves(found) {
		found = "off"
	}
	configured.GOWORK = found
	return configured, file
}
