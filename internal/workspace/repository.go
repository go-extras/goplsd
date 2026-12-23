package workspace

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/go-extras/goplsd/internal/project"
)

// Repository returns the Git directory that all worktrees of a repository
// share. It fails outside a repository.
func (r *Resolver) Repository(ctx context.Context, dir string) (string, error) {
	environment := r.baseEnvironment()
	git, err := executablePath("git", environment)
	if err != nil {
		return "", err
	}
	common, err := r.command(ctx, git, dir, environmentList(environment), []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
	if err != nil {
		return "", err
	}
	return project.CanonicalPath(filepath.FromSlash(strings.TrimRight(string(common), "\r\n")))
}
