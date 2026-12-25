package testdir

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// UseHome makes dir the home directory of a test. It turns the telemetry of the
// Go command off there: its monitor outlives the command, and a file that it
// writes late makes the removal of the directory fail.
func UseHome(t testing.TB, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	// XDG_CONFIG_HOME can name the developer's own directory. The resolver
	// removes this variable, so its commands use the default one.
	config := ".config"
	if runtime.GOOS == "darwin" {
		config = filepath.Join("Library", "Application Support")
	}
	telemetry := filepath.Join(dir, config, "go", "telemetry")
	if err := os.MkdirAll(telemetry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off 2026-01-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}
