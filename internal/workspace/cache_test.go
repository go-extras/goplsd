package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// The Go command decides where its caches are. The check for access has to
// look at the same directories.
func TestCacheDirectoriesMatchTheGoCommand(t *testing.T) {
	c := qt.New(t)
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "other"))
	sdk := testResolver(t).goPath
	base := []string{"PATH=" + os.Getenv("PATH"), "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "HOME=" + home, "USERPROFILE=" + home,
		"LOCALAPPDATA=" + filepath.Join(home, "local"), "XDG_CACHE_HOME=" + filepath.Join(home, "other")}
	for _, extra := range [][]string{
		nil,
		{"GOPATH=" + filepath.Join(home, "path")},
		{"GOMODCACHE=" + filepath.Join(home, "modules"), "GOCACHE=" + filepath.Join(home, "builds")},
	} {
		r := NewResolver(sdk, append(append([]string{}, base...), extra...))
		output, err := runCommand(t.Context(), sdk, home, environmentList(r.baseEnvironment()), []string{"env", "GOMODCACHE", "GOCACHE"})
		c.Assert(err, qt.IsNil)
		c.Check(r.CacheDirectories(project.Profile{}), qt.DeepEquals, strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r", "")), "\n"), qt.Commentf("%q", extra))
	}
}
