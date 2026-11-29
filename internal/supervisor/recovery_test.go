package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

func recoveryFixtureFile(t *testing.T, dir, prefix, name string) string {
	t.Helper()
	parent, err := localipc.TempDir(dir, prefix)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, name)
	if err := os.WriteFile(path, []byte("owned recovery fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRuntimeRecoveryPreservesSelectedUpgradeFiles(t *testing.T) {
	p := lifecyclePool(t, 1) // Holds the same singleton lock as startup recovery.
	dir := p.options.RuntimeDir
	binary := recoveryFixtureFile(t, dir, "candidate-", "gopls")
	manifest := recoveryFixtureFile(t, dir, "candidate-", "gopls.manifest.json")
	stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned-copy")
	epoch := recoveryFixtureFile(t, dir, "epoch-", "credential")
	unrelated := recoveryFixtureFile(t, dir, "other-", "keep")
	if err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: binary, Manifest: manifest}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{binary, manifest, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("recovery removed a selected or unrelated file", path, err)
		}
	}
	for _, path := range []string{filepath.Dir(stale), filepath.Dir(epoch)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("recovery retained stale owned directory", path, err)
		}
	}
}

func TestRuntimeRecoveryRejectsUnverifiedCandidates(t *testing.T) {
	p := lifecyclePool(t, 1)
	dir := p.options.RuntimeDir
	binary := recoveryFixtureFile(t, dir, "installed-", "gopls")
	path := filepath.Join(dir, "candidate-unexpected-file")
	if err := os.WriteFile(path, []byte("must not remove"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: binary, Manifest: binary})
	requireCode(t, err, contract.CodePermissionDenied)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("recovery deleted an unverified candidate", err)
	}
}
