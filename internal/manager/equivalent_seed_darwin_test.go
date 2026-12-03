//go:build darwin

package manager

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func runSeedGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	git, err := exec.LookPath("git")
	qt.New(t).Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// #nosec G204 -- arguments contain only test-owned paths and fixed Git operations.
	command := exec.CommandContext(ctx, git, arguments...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
	output, err := command.CombinedOutput()
	qt.New(t).Assert(err, qt.IsNil, qt.Commentf("git %q: %s", arguments, output))
}

func seedGitDirectory(t *testing.T, root string) string {
	t.Helper()
	marker := filepath.Join(root, ".git")
	info, err := os.Stat(marker)
	qt.New(t).Assert(err, qt.IsNil)
	if info.IsDir() {
		return marker
	}
	data, err := os.ReadFile(marker) // #nosec G304 -- marker belongs to the test-owned repository.
	qt.New(t).Assert(err, qt.IsNil)
	path, found := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	qt.New(t).Assert(found && filepath.IsAbs(path), qt.IsTrue, qt.Commentf("marker=%q", data))
	return filepath.Clean(path)
}

func TestEquivalentLinkedWorktreeSeedsInventoryAndDirtyTreeFallsBack(t *testing.T) {
	c := qt.New(t)
	physical := func(path string) string {
		resolved, err := filepath.EvalSymlinks(path)
		c.Assert(err, qt.IsNil)
		return resolved
	}
	repository := physical(t.TempDir())
	runSeedGit(t, repository, "init", "-b", "main")
	names := []string{"data.txt"}
	for index := range 255 {
		names = append(names, fmt.Sprintf("pkg/file-%03d.go", index))
	}
	c.Assert(os.MkdirAll(filepath.Join(repository, "pkg"), 0o700), qt.IsNil)
	file := filepath.Join(repository, names[0])
	c.Assert(os.WriteFile(file, []byte("initial"), 0o600), qt.IsNil)
	for _, name := range names[1:] {
		c.Assert(os.WriteFile(filepath.Join(repository, name), []byte("package pkg\n"), 0o600), qt.IsNil)
	}
	runSeedGit(t, repository, "add", ".")
	runSeedGit(t, repository, "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	equivalent := filepath.Join(physical(t.TempDir()), "equivalent")
	transformed := filepath.Join(physical(t.TempDir()), "transformed")
	dirty := filepath.Join(physical(t.TempDir()), "dirty")
	runSeedGit(t, repository, "worktree", "add", "--detach", equivalent, "HEAD")
	runSeedGit(t, repository, "worktree", "add", "--detach", transformed, "HEAD")
	runSeedGit(t, repository, "worktree", "add", "--detach", dirty, "HEAD")

	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, root := range []string{repository, equivalent, transformed, dirty} {
		// #nosec G302 -- this is a directory inside the test-owned repository.
		c.Assert(os.Chmod(filepath.Join(root, "pkg"), 0o700), qt.IsNil)
		for _, name := range names {
			path := filepath.Join(root, name)
			c.Assert(os.Chmod(path, 0o600), qt.IsNil)
			c.Assert(os.Chtimes(path, old, old), qt.IsNil)
		}
		runSeedGit(t, root, "update-index", "--really-refresh")
	}
	transformedFile := filepath.Join(transformed, "data.txt")
	c.Assert(os.WriteFile(transformedFile, []byte("changed"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(transformedFile, old, old), qt.IsNil)
	dirtyFile := filepath.Join(dirty, "data.txt")
	c.Assert(os.WriteFile(dirtyFile, []byte("changed"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(dirtyFile, old.Add(time.Minute), old.Add(time.Minute)), qt.IsNil)

	factory := &startupInventoryFactory{fakeFactory: &fakeFactory{}}
	manager := newTestManager(t, factory, nil)
	spec := func(key, root string) Spec {
		return Spec{Key: key, ContextID: key, ProjectID: "project", RepositoryID: "repository",
			GitDirectory: seedGitDirectory(t, root), Root: root, ReadRoots: []string{root},
			ProfileKey: "profile", ShardKey: "shard", Indexed: true}
	}
	acquire(t, manager, spec("base", repository), "base-client")
	acquire(t, manager, spec("equivalent", equivalent), "equivalent-client")
	acquire(t, manager, spec("transformed", transformed), "transformed-client")
	acquire(t, manager, spec("dirty", dirty), "dirty-client")

	c.Assert(factory.inputs, qt.HasLen, 4)
	c.Assert(manager.Status().IndexedInventorySeeds, qt.Equals, uint64(1))
	c.Assert(factory.inputs[0].Entries[file].Digest, qt.Equals, sha256.Sum256([]byte("initial")))
	c.Assert(factory.inputs[1].Entries[filepath.Join(equivalent, "data.txt")].Digest,
		qt.Equals, factory.inputs[0].Entries[file].Digest)
	c.Assert(factory.inputs[1].HashedBytes, qt.Equals, factory.inputs[1].Bytes)
	c.Assert(factory.inputs[1].ReusedBytes, qt.Equals, int64(0))
	c.Assert(factory.inputs[2].Entries[transformedFile].Digest, qt.Equals, sha256.Sum256([]byte("changed")))
	c.Assert(factory.inputs[2].HashedBytes, qt.Equals, factory.inputs[2].Bytes)
	c.Assert(factory.inputs[2].ReusedBytes, qt.Equals, int64(0))
	c.Assert(factory.inputs[3].Entries[dirtyFile].Digest, qt.Equals, sha256.Sum256([]byte("changed")))
	c.Assert(factory.inputs[3].HashedBytes >= int64(len("changed")), qt.IsTrue)
}

func TestEquivalentSeedVerifierFailureFallsBackAndCancellationStops(t *testing.T) {
	spec := func(key, root string) Spec {
		return Spec{Key: key, ContextID: key, ProjectID: "project", RepositoryID: "repository",
			GitDirectory: filepath.Join(root, ".git"), Root: root, ReadRoots: []string{root},
			ProfileKey: "profile", ShardKey: "shard", Indexed: true}
	}
	prepare := func(t *testing.T, root string) {
		t.Helper()
		qt.New(t).Assert(os.WriteFile(filepath.Join(root, "data.txt"), []byte("initial"), 0o600), qt.IsNil)
	}

	t.Run("fallback", func(t *testing.T) {
		c := qt.New(t)
		from, to := t.TempDir(), t.TempDir()
		prepare(t, from)
		prepare(t, to)
		factory := &startupInventoryFactory{fakeFactory: &fakeFactory{}}
		manager := newTestManager(t, factory, nil)
		acquire(t, manager, spec("base", from), "base-client")
		calls := 0
		manager.scanEquivalent = func(context.Context, watch.Options, watch.Snapshot, string, string, string, string) (watch.Snapshot, bool, error) {
			calls++
			return watch.Snapshot{}, false, errors.New("transient verifier failure")
		}
		acquire(t, manager, spec("target", to), "target-client")
		c.Assert(calls, qt.Equals, 1)
		c.Assert(factory.inputs, qt.HasLen, 2)
		c.Assert(factory.inputs[1].Entries[filepath.Join(to, "data.txt")].Digest, qt.Equals, sha256.Sum256([]byte("initial")))
		c.Assert(manager.Status().IndexedInventorySeeds, qt.Equals, uint64(0))
	})

	t.Run("cancellation", func(t *testing.T) {
		c := qt.New(t)
		from, to := t.TempDir(), t.TempDir()
		prepare(t, from)
		prepare(t, to)
		factory := &startupInventoryFactory{fakeFactory: &fakeFactory{}}
		manager := newTestManager(t, factory, nil)
		acquire(t, manager, spec("base", from), "base-client")
		ctx, cancel := context.WithCancel(t.Context())
		manager.scanEquivalent = func(callContext context.Context, _ watch.Options, _ watch.Snapshot, _, _, _, _ string) (watch.Snapshot, bool, error) {
			cancel()
			<-callContext.Done()
			return watch.Snapshot{}, false, callContext.Err()
		}
		_, err := manager.Acquire(ctx, spec("target", to), "target-client", 0)
		code(t, err, contract.CodeCancelled)
		c.Assert(factory.inputs, qt.HasLen, 1)
	})
}
