//go:build linux || darwin

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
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

func TestRuntimeRecoveryPreservesEverySelectedSymlinkHop(t *testing.T) {
	for _, test := range []struct {
		name     string
		relative bool
		manifest bool
	}{
		{name: "absolute executable"},
		{name: "relative executable", relative: true},
		{name: "absolute manifest", manifest: true},
		{name: "relative manifest", relative: true, manifest: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := lifecyclePool(t, 1)
			dir := p.options.RuntimeDir
			target := recoveryFixtureFile(t, dir, "candidate-", "selected-file")
			linkTarget := target
			if test.manifest {
				// The installed manifest must itself be regular: only its parent
				// directories are aliases in this qualification-compatible case.
				linkTarget = filepath.Dir(target)
			}
			middle := recoveryFixtureLink(t, dir, linkTarget, test.relative)
			selected := recoveryFixtureLink(t, dir, middle, test.relative)
			if test.manifest {
				selected = filepath.Join(selected, filepath.Base(target))
			}
			other := recoveryFixtureFile(t, dir, "candidate-", "other-selected-file")
			stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
			options := Options{RuntimeDir: dir, Executable: selected, Manifest: other}
			if test.manifest {
				options.Executable, options.Manifest = other, selected
			}
			// #nosec G304 -- Reads only the test-owned selected chain.
			before, err := os.ReadFile(selected)
			if err != nil {
				t.Fatal("selected chain was not valid before recovery", err)
			}
			if err := removeStaleRuntime(options); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- Reopens the same owned selected chain after cleanup.
			after, err := os.ReadFile(selected)
			if err != nil || string(after) != string(before) {
				t.Fatalf("recovery broke selected symlink chain: content=%q error=%v", after, err)
			}
			for _, path := range []string{middle, target, other} {
				if _, err := os.Lstat(path); err != nil {
					t.Fatal("recovery removed a selected chain component", err)
				}
			}
			if _, err := os.Stat(filepath.Dir(stale)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("recovery retained abandoned candidate", err)
			}
		})
	}
}

func recoveryFixtureLink(t *testing.T, dir, target string, relative bool) string {
	t.Helper()
	parent, err := localipc.TempDir(dir, "candidate-")
	if err != nil {
		t.Fatal(err)
	}
	if relative {
		target, err = filepath.Rel(parent, target)
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(parent, "selected")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRuntimeRecoveryPreservesSymlinksBeforeDotDot(t *testing.T) {
	for _, inLinkTarget := range []bool{false, true} {
		name := "selected path"
		if inLinkTarget {
			name = "relative link target"
		}
		t.Run(name, func(t *testing.T) {
			p := lifecyclePool(t, 1)
			dir := p.options.RuntimeDir
			target := recoveryFixtureFile(t, dir, "candidate-", "gopls")
			nested := filepath.Join(filepath.Dir(target), "nested")
			if err := os.Mkdir(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			middle := recoveryFixtureLink(t, dir, nested, true)
			var selected string
			if inLinkTarget {
				// Do not Join/Rel this raw target: the middle symlink must be
				// followed before the OS applies the subsequent parent step.
				raw := "../" + filepath.Base(filepath.Dir(middle)) + "/selected/../gopls"
				selected = recoveryFixtureLink(t, dir, raw, false)
			} else {
				selected = recoveryFixtureLink(t, dir, middle, true) + "/../gopls"
			}
			manifest := recoveryFixtureFile(t, dir, "candidate-", "manifest")
			stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
			// #nosec G304 -- Reads the owned chain with kernel symlink/.. semantics.
			before, err := os.ReadFile(selected)
			if err != nil {
				t.Fatal("selected chain was not valid before recovery", err)
			}
			if err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: selected, Manifest: manifest}); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- Reopens the same selected chain after cleanup.
			after, err := os.ReadFile(selected)
			if err != nil || string(after) != string(before) {
				t.Fatalf("recovery changed symlink/.. traversal: content=%q error=%v", after, err)
			}
			if _, err := os.Stat(filepath.Dir(stale)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("recovery retained abandoned candidate", err)
			}
		})
	}
}

func TestRuntimeRecoveryRefusesUnresolvedChainsBeforeRemoval(t *testing.T) {
	for _, test := range []struct {
		name   string
		target string
	}{
		{name: "cycle", target: "selected"},
		{name: "missing target", target: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := lifecyclePool(t, 1)
			dir := p.options.RuntimeDir
			selected := recoveryFixtureLink(t, dir, test.target, false)
			manifest := recoveryFixtureFile(t, dir, "candidate-", "manifest")
			stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
			err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: selected, Manifest: manifest})
			if test.name == "cycle" {
				requireCode(t, err, contract.CodeResourceExhausted)
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal("missing target was not reported", err)
			}
			for _, path := range []string{selected, manifest, stale} {
				if _, err := os.Lstat(path); err != nil {
					t.Fatal("failed resolution still removed an owned path", err)
				}
			}
		})
	}
}
