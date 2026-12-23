//go:build unix

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// A pipe without a writer holds every reader in open, as macOS does until the
// user allows the access to a volume.
func TestBlockedCacheIsNamed(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := t.TempDir()
	blocked, own := filepath.Join(directory, "service-cache"), filepath.Join(directory, "own-cache")
	c.Assert(unix.Mkfifo(blocked, 0o600), qt.IsNil)
	c.Assert(os.Mkdir(own, 0o700), qt.IsNil)
	s, _ := testServiceConfigured(t, t.TempDir(), func(config *Config) {
		config.Environment = append(config.Environment, "GOMODCACHE="+blocked, "GOCACHE="+own)
	})
	add := func(profile project.Profile) string {
		root := t.TempDir()
		c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/access\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
		added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: root, Discovery: "none", DefaultProfile: "default", Profiles: map[string]project.Profile{"default": profile}}})
		c.Assert(added.Error, qt.IsNil)
		return root
	}
	root, separate := add(project.Profile{}), add(project.Profile{Env: map[string]string{"GOMODCACHE": own}})

	response := s.Control(t.Context(), Request{Version: 1, Operation: "access"})
	reason, _, ok := response.Error.BlockedAccess()
	c.Assert(ok, qt.IsTrue)
	c.Assert(reason, qt.Contains, blocked)
	response = s.Control(t.Context(), Request{Version: 1, Operation: "doctor", Selection: bridge.Selection{Root: root}})
	doctor, ok := response.Result.(Doctor)
	c.Assert(ok, qt.IsTrue)
	c.Assert(doctor.Healthy, qt.IsFalse)
	c.Assert(doctor.Error.Message, qt.Contains, blocked)
	c.Assert(s.Access(t.Context(), bridge.Selection{Root: separate}), qt.IsNil)
	c.Assert(s.Access(t.Context(), bridge.Selection{CWD: separate}), qt.IsNil)
	c.Assert(s.Access(t.Context(), bridge.Selection{Roots: []string{watch.PathURI(separate)}}), qt.IsNil)
	for _, selection := range []bridge.Selection{{CWD: root}, {Roots: []string{watch.PathURI(root), watch.PathURI(separate)}}} {
		c.Assert(s.Access(t.Context(), selection), qt.ErrorMatches, ".*service-cache.*")
	}

	for operation, named := range map[string]bool{"status": true, "support": false} {
		response = s.Control(t.Context(), Request{Version: 1, Operation: operation})
		c.Assert(response.Error, qt.IsNil)
		status, ok := response.Result.(Status)
		c.Assert(ok, qt.IsTrue)
		c.Assert(status.Access.Code, qt.Equals, contract.CodeNotReady)
		data, err := json.Marshal(status.Access)
		c.Assert(err, qt.IsNil)
		if named {
			c.Assert(string(data), qt.Contains, blocked)
		} else {
			c.Assert(string(data), qt.Not(qt.Contains), directory)
			c.Assert(string(data), qt.Contains, "Ask the user to")
		}
	}

	writer, err := os.OpenFile(blocked, os.O_WRONLY, 0) // #nosec G304 -- The pipe is in this test's temporary directory.
	c.Assert(err, qt.IsNil)
	c.Assert(writer.Close(), qt.IsNil)
}

// The caches of a project count in all its checkouts, and for a context that
// is selected by its ID.
func TestAccessUsesTheProfileOfTheCheckout(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	blocked, repository := filepath.Join(base, "own-cache"), filepath.Join(base, "repository")
	module := filepath.Join(repository, "go")
	c.Assert(os.MkdirAll(module, 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.com/access\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	gitRun(t, t.Context(), repository, "init", "-q")
	gitRun(t, t.Context(), repository, "add", ".")
	gitRun(t, t.Context(), repository, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-qm", "initial")
	outside, inside := filepath.Join(base, "outside"), filepath.Join(repository, ".worktrees", "inside")
	for _, worktree := range []string{outside, inside} {
		gitRun(t, t.Context(), repository, "worktree", "add", "-q", "--detach", worktree)
	}
	s, _ := testService(t)
	add := func(root string, profile project.Profile) {
		added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: root, Discovery: "git", DefaultProfile: "default", Profiles: map[string]project.Profile{"default": profile}}})
		c.Assert(added.Error, qt.IsNil)
	}
	c.Assert(os.Mkdir(blocked, 0o700), qt.IsNil)
	add(module, project.Profile{Env: map[string]string{"GOMODCACHE": blocked}})
	resolved, err := s.resolve(t.Context(), bridge.Selection{Root: filepath.Join(outside, "go")})
	c.Assert(err, qt.IsNil)

	c.Assert(os.Remove(blocked), qt.IsNil)
	c.Assert(unix.Mkfifo(blocked, 0o600), qt.IsNil)
	for _, selection := range []bridge.Selection{
		{Root: module}, {Root: filepath.Join(outside, "go")}, {Root: filepath.Join(inside, "go")}, {ContextID: resolved.ID},
	} {
		c.Check(s.Access(t.Context(), selection), qt.ErrorMatches, ".*own-cache.*", qt.Commentf("%+v", selection))
	}
	// A worktree with a registration of its own has its own profile.
	add(filepath.Join(outside, "go"), project.Profile{})
	c.Assert(s.Access(t.Context(), bridge.Selection{Root: filepath.Join(outside, "go")}), qt.IsNil)
	c.Assert(s.Access(t.Context(), bridge.Selection{ContextID: resolved.ID}), qt.ErrorMatches, ".*own-cache.*")

	// A check that was cut short does not say that everything is readable.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = s.Access(ctx, bridge.Selection{Root: module})
	c.Assert(failureData(err).Code, qt.Equals, contract.CodeCancelled)
	c.Assert(s.Control(ctx, Request{Version: 1, Operation: "status"}).Error, qt.IsNotNil)

	writer, err := os.OpenFile(blocked, os.O_WRONLY, 0) // #nosec G304 -- The pipe is in this test's temporary directory.
	c.Assert(err, qt.IsNil)
	c.Assert(writer.Close(), qt.IsNil)
}

// The first registry format does not tell where a link in a root leads.
func TestAccessFindsAProjectBehindALink(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	root, link, blocked := filepath.Join(base, "real"), filepath.Join(base, "link"), filepath.Join(base, "own-cache")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.Symlink(root, link), qt.IsNil)
	c.Assert(unix.Mkfifo(blocked, 0o600), qt.IsNil)
	s, _ := testServiceConfigured(t, base, func(*Config) {})
	registry, err := json.Marshal(map[string]any{"version": 1, "projects": []any{map[string]any{
		"id": "p-old", "root": link, "discovery": "none", "defaultProfile": "default",
		"profiles": map[string]any{"default": map[string]any{"env": map[string]string{"GOMODCACHE": blocked}}},
	}}})
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(base, "config", "registry.json"), registry, 0o600), qt.IsNil)
	for _, selected := range []string{root, link} {
		c.Check(s.Access(t.Context(), bridge.Selection{Root: selected}), qt.ErrorMatches, ".*own-cache.*", qt.Commentf("%s", selected))
	}
	writer, err := os.OpenFile(blocked, os.O_WRONLY, 0) // #nosec G304 -- The pipe is in this test's temporary directory.
	c.Assert(err, qt.IsNil)
	c.Assert(writer.Close(), qt.IsNil)
}
