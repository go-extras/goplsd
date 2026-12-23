package workspace

import (
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// CacheDirectories returns the module cache and the build cache of a profile.
// It does not run Go, which can itself wait for access to one of them.
func (r *Resolver) CacheDirectories(configured project.Profile) []string {
	environment := r.baseEnvironment()
	maps.Copy(environment, configured.Env)
	modules, builds := environment["GOMODCACHE"], environment["GOCACHE"]
	home := cmp.Or(environment["HOME"], environment["USERPROFILE"])
	if modules == "" {
		if first := filepath.SplitList(environment["GOPATH"]); len(first) != 0 && first[0] != "" {
			modules = filepath.Join(first[0], "pkg", "mod")
		} else if home != "" {
			modules = filepath.Join(home, "go", "pkg", "mod")
		}
	}
	if builds == "" {
		// os.UserCacheDir would use variables that a Go command does not get.
		switch runtime.GOOS {
		case "windows":
			builds = filepath.Join(environment["LOCALAPPDATA"], "go-build")
		case "darwin":
			builds = filepath.Join(home, "Library", "Caches", "go-build")
		default:
			builds = filepath.Join(home, ".cache", "go-build")
		}
	}
	var directories []string
	for _, directory := range []string{modules, builds} {
		if filepath.IsAbs(directory) {
			directories = append(directories, directory)
		}
	}
	return directories
}

func validateCacheEnvironment(environment map[string]string) error {
	for _, key := range []string{"GOCACHE", "GOMODCACHE"} {
		if value := environment[key]; value != "" {
			if !filepath.IsAbs(value) || strings.ContainsRune(value, 0) {
				return failure(contract.CodeCacheUnavailable, nil)
			}
			if err := validateCachePath(value); err != nil {
				return failure(contract.CodeCacheUnavailable, err)
			}
		}
	}
	if value := environment["GOPATH"]; value != "" {
		for _, path := range filepath.SplitList(value) {
			if path == "" || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
				return failure(contract.CodeCacheUnavailable, nil)
			}
			if err := validateCachePath(path); err != nil {
				return failure(contract.CodeCacheUnavailable, err)
			}
		}
	}
	return nil
}

// validateCachePath accepts a cache directory that has not been created yet,
// but rejects a non-directory component, inaccessible ancestor, or unavailable
// filesystem root. It never creates or modifies the selected path.
func validateCachePath(path string) error {
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		switch {
		case err == nil && info.IsDir():
			return nil
		case err == nil:
			return errors.New("cache path has a non-directory component")
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
		// A cache behind a dangling mount symlink is unavailable. A missing
		// directory below an accessible parent may instead be a fresh cache.
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("cache symlink target is unavailable")
		}
		parent := filepath.Dir(current)
		if parent == current {
			return errors.New("cache filesystem root is unavailable")
		}
	}
}
