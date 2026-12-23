package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
)

func linkSDK(t *testing.T, kind, link, sdk string) {
	t.Helper()
	c := qt.New(t)
	if kind == "symlink" {
		c.Assert(os.Symlink(sdk, link), qt.IsNil)
		return
	}
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:SDK_LINK -Target $env:SDK_TARGET")
	cmd.Env = append(os.Environ(), "SDK_LINK="+link, "SDK_TARGET="+sdk)
	output, err := cmd.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
}

// Exercise a real indexed attach, then switch the same launcher to a second
// SDK with identical go.exe bytes. A cached profile must follow the switch.
func TestLinkedGoSDK(t *testing.T) {
	for _, kind := range []string{"junction", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			c := qt.New(t)
			sdk := filepath.Dir(filepath.Dir(testGo(t)))
			link := filepath.Join(t.TempDir(), "sdk")
			linkSDK(t, kind, link, sdk)
			program := filepath.Join(link, "bin", "go.exe")
			s, _ := testServiceConfigured(t, t.TempDir(), func(config *Config) { config.Go = program })
			root, err := project.CanonicalPath(t.TempDir())
			c.Assert(err, qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/linked\n\ngo 1.26.0\n"), 0o600), qt.IsNil)
			// Import a standard package so the index must inventory SDK sources.
			const source = "package linked\nimport \"strings\"\nfunc Value() string { return strings.TrimSpace(\" example \") }\n"
			c.Assert(os.WriteFile(filepath.Join(root, "linked.go"), []byte(source), 0o600), qt.IsNil)
			registered, err := s.registry.Add(t.Context(), project.Config{Root: root, Discovery: "none",
				Profiles: map[string]project.Profile{"default": {CGO: "0", GOWORK: "off"}}})
			c.Assert(err, qt.IsNil)
			binding, err := s.AttachInitialization(t.Context(), bridge.Selection{Root: root, Indexed: true}, "linked")
			c.Assert(err, qt.IsNil)
			c.Assert(binding.Release(), qt.IsNil)
			resolved, err := s.resolver.ResolveIndexed(t.Context(), registered, root, "", s.config.BackendIdentity)
			c.Assert(err, qt.IsNil)
			c.Assert(resolved.Profile.GoPath, qt.Not(qt.Equals), program)
			physical, err := os.Stat(resolved.Profile.GoPath)
			c.Assert(err, qt.IsNil)
			selected, err := os.Stat(program)
			c.Assert(err, qt.IsNil)
			c.Assert(os.SameFile(physical, selected), qt.IsTrue)
			c.Assert(resolved.Profile.Environment, qt.Contains, "GOROOT="+filepath.Dir(filepath.Dir(resolved.Profile.GoPath)))

			// A direct go command only needs pkg/tool to identify its SDK for go env.
			other, err := project.CanonicalPath(t.TempDir())
			c.Assert(err, qt.IsNil)
			c.Assert(os.MkdirAll(filepath.Join(other, "pkg", "tool"), 0o700), qt.IsNil)
			c.Assert(os.Mkdir(filepath.Join(other, "bin"), 0o700), qt.IsNil)
			// #nosec G304 G703 -- Copy the selected SDK command into the test-owned SDK.
			data, err := os.ReadFile(program)
			c.Assert(err, qt.IsNil)
			replacement := filepath.Join(other, "bin", "go.exe")
			// #nosec G703 -- The destination is a fixed child of a fresh test directory.
			c.Assert(os.WriteFile(replacement, data, 0o600), qt.IsNil)
			c.Assert(os.Chtimes(replacement, selected.ModTime(), selected.ModTime()), qt.IsNil)
			c.Assert(os.Remove(link), qt.IsNil)
			linkSDK(t, kind, link, other)
			again, err := s.resolver.ResolveIndexed(t.Context(), registered, root, "", s.config.BackendIdentity)
			c.Assert(err, qt.IsNil)
			c.Assert(again.Profile.GoPath, qt.Equals, replacement)
			c.Assert(again.Profile.GoVersion, qt.Equals, resolved.Profile.GoVersion)
			c.Assert(again.Profile.Environment, qt.Contains, "GOROOT="+other)
			c.Assert(again.Profile.Fingerprint, qt.Not(qt.Equals), resolved.Profile.Fingerprint)
			c.Assert(again.Profile.ShardKey, qt.Not(qt.Equals), resolved.Profile.ShardKey)
			c.Assert(again.ID, qt.Not(qt.Equals), resolved.ID)

			c.Assert(testdir.Remove(replacement), qt.IsNil) // It has just run.
			_, err = s.AttachInitialization(t.Context(), bridge.Selection{Root: root, Indexed: true}, "broken")
			failure, ok := errors.AsType[*contract.Error](err)
			c.Assert(ok, qt.IsTrue)
			c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
			c.Assert(failure.Data().Message, qt.Contains, "Go SDK")
			c.Assert(failure.Data().Message, qt.Not(qt.Contains), link)
		})
	}
}
