//go:build windows

package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestRuntimeRecoveryPreservesExtendedDOSSelectedFiles(t *testing.T) {
	for _, test := range []struct {
		name     string
		binary   bool
		manifest bool
	}{
		{name: "executable alias", binary: true},
		{name: "manifest alias", manifest: true},
		{name: "both aliases", binary: true, manifest: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := lifecyclePool(t, 1)
			dir := p.options.RuntimeDir
			binary := recoveryFixtureFile(t, dir, "candidate-", "gopls.exe")
			manifest := recoveryFixtureFile(t, dir, "candidate-", "manifest")
			stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
			options := Options{RuntimeDir: dir, Executable: binary, Manifest: manifest}
			if test.binary {
				options.Executable = `\\?\` + binary
			}
			if test.manifest {
				options.Manifest = `\\?\` + manifest
			}
			for _, path := range []string{options.Executable, options.Manifest} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal("selected DOS alias was not valid before recovery", err)
				}
			}
			if err := removeStaleRuntime(options); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{binary, manifest, options.Executable, options.Manifest} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal("recovery removed a selected file addressed through a DOS alias", err)
				}
			}
			if _, err := os.Stat(filepath.Dir(stale)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("recovery retained abandoned candidate", err)
			}
		})
	}
}

func TestRuntimeRecoveryRefusesOtherWindowsNamespacesBeforeRemoval(t *testing.T) {
	for _, test := range []struct {
		name string
		path string
	}{
		{name: "remote share", path: `\\unresolved.invalid\share\gopls.exe`},
		{name: "extended remote share", path: `\\?\UNC\unresolved.invalid\share\gopls.exe`},
		{name: "device path", path: `\\.\C:\gopls.exe`},
		{name: "device namespace", path: `\\?\GLOBALROOT\Device\HarddiskVolume1\gopls.exe`},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := lifecyclePool(t, 1)
			dir := p.options.RuntimeDir
			manifest := recoveryFixtureFile(t, dir, "candidate-", "manifest")
			stale := recoveryFixtureFile(t, dir, "candidate-", "abandoned")
			err := removeStaleRuntime(Options{RuntimeDir: dir, Executable: test.path, Manifest: manifest})
			requireCode(t, err, contract.CodeInvalidConfiguration)
			for _, path := range []string{manifest, stale} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal("namespace rejection still removed an owned path", err)
				}
			}
		})
	}
}
