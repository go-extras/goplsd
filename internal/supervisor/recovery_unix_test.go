//go:build linux || darwin

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/localipc"
)

func TestRuntimeRecoveryPreservesSelectedSymlinkAndTarget(t *testing.T) {
	p := lifecyclePool(t, 1)
	dir := p.options.RuntimeDir
	target := recoveryFixtureFile(t, dir, "candidate-", "gopls")
	aliasDir, err := localipc.TempDir(dir, "candidate-")
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(aliasDir, "selected")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	manifest := recoveryFixtureFile(t, dir, "candidate-", "manifest")
	stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
	if err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: alias, Manifest: manifest}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{alias, target, manifest} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal("recovery broke the selected path or its target", path, err)
		}
	}
	if _, err := os.Stat(filepath.Dir(stale)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recovery retained abandoned candidate", err)
	}
}
