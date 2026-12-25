package testdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// UseHome makes dir the home directory of a test. It turns the telemetry of the
// Go command off there: its monitor outlives the command, and a file that it
// writes late makes the removal of the directory fail.
func UseHome(t testing.TB, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(config, dir+string(filepath.Separator)) {
		return // The developer's own directory outside of dir.
	}
	telemetry := filepath.Join(config, "go", "telemetry")
	if err := os.MkdirAll(telemetry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off 2026-01-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}
