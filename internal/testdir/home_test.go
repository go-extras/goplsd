package testdir

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestUseHomeTurnsTelemetryOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not use HOME")
	}
	c := qt.New(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	UseHome(t, home)
	output, err := exec.CommandContext(t.Context(), "go", "telemetry").Output()
	c.Assert(err, qt.IsNil)
	c.Assert(strings.TrimSpace(string(output)), qt.Equals, "off")

	other := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", other)
	UseHome(t, t.TempDir())
	entries, err := filepath.Glob(filepath.Join(other, "*"))
	c.Assert(err, qt.IsNil)
	c.Assert(entries, qt.HasLen, 0)
}
