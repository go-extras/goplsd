package testdir

import (
	"os"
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
	for _, config := range []string{"", "relative", t.TempDir()} {
		c := qt.New(t)
		t.Setenv("XDG_CONFIG_HOME", config)
		UseHome(t, t.TempDir())
		if filepath.IsAbs(config) {
			entries, err := os.ReadDir(config)
			c.Assert(err, qt.IsNil)
			c.Assert(entries, qt.HasLen, 0)
		}
		t.Setenv("XDG_CONFIG_HOME", "")
		output, err := exec.CommandContext(t.Context(), "go", "telemetry").Output()
		c.Assert(err, qt.IsNil)
		c.Assert(strings.TrimSpace(string(output)), qt.Equals, "off")
	}
}
