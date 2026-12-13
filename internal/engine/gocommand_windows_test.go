package engine

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

// The session can find the SDK through a junction even after the profile
// has selected its physical launcher. A different target must still fail.
func TestLinkedSDKOnSessionPath(t *testing.T) {
	c := qt.New(t)
	link := filepath.Join(t.TempDir(), "linked bin")
	bin := t.TempDir()
	program := filepath.Join(bin, "go.exe")
	c.Assert(os.WriteFile(program, nil, 0o600), qt.IsNil)
	cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$ErrorActionPreference='Stop'; New-Item -ItemType Junction -Path $env:SDK_LINK -Target $env:SDK_TARGET")
	cmd.Env = append(os.Environ(), "SDK_LINK="+link, "SDK_TARGET="+bin)
	output, err := cmd.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))

	identity := contract.Identity{ContextID: "test", Generation: 1, BackendEpoch: 1}
	linked := filepath.Join(link, "go.exe")
	c.Assert(checkGo(identity, program, []string{"PATH=" + link}), qt.IsNil)
	c.Assert(checkGo(identity, linked, []string{"PATH=" + bin}), qt.IsNil)
	other := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(other, "go.exe"), nil, 0o600), qt.IsNil)
	c.Assert(checkGo(identity, linked, []string{"PATH=" + other}), qt.IsNotNil)

	c.Assert(os.Remove(link), qt.IsNil)
	err = checkGo(identity, linked, []string{"PATH=" + bin})
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Identity, qt.Equals, identity)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(failure.Data().Message, qt.Contains, "Go SDK")
	c.Assert(failure.Data().Message, qt.Not(qt.Contains), link)
}
