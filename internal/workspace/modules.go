package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// maxModuleWalk bounds the directories that a search for modules reads.
const maxModuleWalk = 20_000

// CheckoutOf returns the root of the innermost checkout around a canonical
// path, or "" if there is none. A checkout that contains the home directory,
// such as one for its settings, does not count: it can have all other projects.
func CheckoutOf(directory string) string {
	home := homeDirectory()
	for dir := directory; home == "" || !Contains(dir, home); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return ""
}

// RepositoryOf returns the Git directory that all worktrees of a checkout share.
func RepositoryOf(checkout string) (string, error) {
	git, err := watch.WorktreeGitDirectory(checkout)
	if err != nil {
		return "", err
	}
	if git != "" {
		return project.CanonicalPath(filepath.Dir(filepath.Dir(git))) // without worktrees/NAME
	}
	git = filepath.Join(checkout, ".git")
	info, err := os.Stat(git)
	if err != nil || !info.Mode().IsRegular() {
		return project.CanonicalPath(git)
	}
	// A submodule and git init --separate-git-dir have a file here, too.
	data, err := os.ReadFile(git) // #nosec G304 -- a file with this name in a checkout is from Git.
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok {
		return project.CanonicalPath(git)
	}
	if target = filepath.FromSlash(target); !filepath.IsAbs(target) {
		target = filepath.Join(checkout, target)
	}
	return project.CanonicalPath(target)
}

// homeDirectory returns "" if the user has none.
func homeDirectory() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if home, err = project.CanonicalPath(home); err != nil {
		return ""
	}
	return home
}

// ModuleOf returns the innermost directory around a path, up to the root of its
// checkout, that has a go.mod or a go.work file, or "" if there is none.
func ModuleOf(path string) string {
	for dir := path; ; dir = filepath.Dir(dir) {
		for _, marker := range []string{"go.mod", "go.work", ".git"} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); err == nil {
				if marker == ".git" {
					return ""
				}
				return dir
			}
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// Modules returns the directories in a checkout that have a go.mod or a
// go.work file, the least deep first. It leaves out other checkouts and the
// directories that the go command ignores. The second result is false if the
// walk ended early or missed a directory. A directory that contains the home
// directory is not searched at all.
func Modules(ctx context.Context, root string) ([]string, bool) {
	if home := homeDirectory(); home != "" && Contains(root, home) {
		return nil, false
	}
	var modules []string
	read, complete := 0, true
	for level := []string{root}; len(level) != 0; {
		var next []string
		for _, directory := range level {
			if read++; read > maxModuleWalk || ctx.Err() != nil {
				return modules, false
			}
			entries, err := os.ReadDir(directory)
			if err != nil {
				// A directory without permission can be the data of a database.
				// Nothing that this user runs finds a module there.
				complete = complete && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission))
				continue
			}
			var children []string
			module, separate := false, false
			for _, entry := range entries {
				name := entry.Name()
				switch {
				case name == ".git":
					separate = directory != root
				case entry.IsDir():
					if !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") && name != "vendor" && name != "node_modules" && name != "testdata" {
						children = append(children, filepath.Join(directory, name))
					}
				case name == "go.mod" || name == "go.work":
					module = module || entry.Type().IsRegular()
				}
			}
			if separate {
				continue
			}
			if module {
				modules = append(modules, directory)
			}
			next = append(next, children...)
		}
		level = next
	}
	return modules, complete
}
